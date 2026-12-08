package common

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"golang.org/x/time/rate"
)

// Adapted from solana-infrastructure/common/mutex_rpc_client.go. The Solana version wraps every
// solana-go RPC method; here the method set belongs to the backend (bitcoind JSON-RPC method
// names or Esplora REST routes), so a backend routes each call through WithRPCLimits.

const (
	// DefaultRPCMethodLimitWindow is the window the per-method request caps apply to when
	// RPCMethodLimitsConfig.Window is zero.
	DefaultRPCMethodLimitWindow = 10 * time.Second
	// DefaultMaxRetryAfter caps a server's Retry-After when RPCMethodLimitsConfig.MaxRetryAfter
	// is zero, so a misbehaving server cannot park a method for hours.
	DefaultMaxRetryAfter = time.Minute

	// defaultRetryAfter is the 429 back-off used when the server sends no usable Retry-After.
	defaultRetryAfter = 10 * time.Second
)

// RPCMethodLimitsConfig caps how many calls of each method a third-party API receives.
type RPCMethodLimitsConfig struct {
	// Window is the period the caps apply to. DefaultRPCMethodLimitWindow when zero.
	Window time.Duration
	// MaxRetryAfter is the longest 429 cool-down honoured. DefaultMaxRetryAfter when zero.
	MaxRetryAfter time.Duration
	// Methods maps a method name to the most calls allowed per Window. A method that is not
	// listed cannot be called.
	Methods map[string]int
}

// MutexRPCClient rate limits the calls a backend makes to a third-party API, per method, and
// serializes them, so a provider with strict limits sees one request at a time. After a 429 only
// the method that got it waits out the Retry-After; other methods keep going.
type MutexRPCClient struct {
	// callSem serializes calls across all methods (a 1-slot semaphore that respects ctx).
	callSem       chan struct{}
	maxRetryAfter time.Duration
	methodComps   map[string]*methodComponents
}

type methodComponents struct {
	limiter *rate.Limiter
	// sem lets one caller of this method in at a time (a 1-slot semaphore that respects ctx).
	sem chan struct{}
	// cooldownUntil gates calls to this method after a 429 response. Guarded by sem.
	cooldownUntil time.Time
}

// NewMutexRPCClient builds the limiter for the methods in config. Every cap must be positive.
func NewMutexRPCClient(config RPCMethodLimitsConfig) (*MutexRPCClient, error) {
	window := config.Window
	if window <= 0 {
		window = DefaultRPCMethodLimitWindow
	}

	maxRetryAfter := config.MaxRetryAfter
	if maxRetryAfter <= 0 {
		maxRetryAfter = DefaultMaxRetryAfter
	}

	if len(config.Methods) == 0 {
		return nil, errors.New("rpc method limits: no methods configured")
	}

	methodComps := make(map[string]*methodComponents, len(config.Methods))

	for method, count := range config.Methods {
		if count <= 0 {
			return nil, fmt.Errorf("rpc method limits: %s: limit must be positive, got %d", method, count)
		}

		methodComps[method] = &methodComponents{
			limiter: newRPCMethodLimiter(window, count),
			sem:     make(chan struct{}, 1),
		}
	}

	return &MutexRPCClient{
		callSem:       make(chan struct{}, 1),
		maxRetryAfter: maxRetryAfter,
		methodComps:   methodComps,
	}, nil
}

func newRPCMethodLimiter(window time.Duration, count int) *rate.Limiter {
	// Reserve ~1/10 of the quota as burst capacity and refill the rest over the window, so
	// burst + refill never exceeds count.
	burst := max(count/10, 1)
	sustained := max(count-burst, 1)

	return rate.NewLimiter(rate.Every(window/time.Duration(sustained)), burst)
}

// RateLimitError is the error a backend returns for a 429 response. RetryAfter is how long the
// server asked the client to wait.
type RateLimitError struct {
	RetryAfter time.Duration
}

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("rate limited (429), retry after %v", e.RetryAfter)
}

// RateLimitErrorFromResponse returns a *RateLimitError when resp is a 429, otherwise nil.
func RateLimitErrorFromResponse(resp *http.Response) error {
	if resp == nil || resp.StatusCode != http.StatusTooManyRequests {
		return nil
	}

	return &RateLimitError{RetryAfter: ParseRetryAfter(resp.Header.Get("Retry-After"))}
}

// ParseRetryAfter interprets a Retry-After header value (seconds or an HTTP date). It returns
// 10s when the value is missing, not positive or unparseable.
func ParseRetryAfter(header string) time.Duration {
	if header == "" {
		return defaultRetryAfter
	}

	if seconds, err := strconv.Atoi(header); err == nil {
		if seconds <= 0 {
			return defaultRetryAfter
		}

		return time.Duration(seconds) * time.Second
	}

	if t, err := http.ParseTime(header); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}

	return defaultRetryAfter
}

// acquire takes the 1-slot semaphore sem, or returns ctx's error if ctx ends first.
func acquire(ctx context.Context, sem chan struct{}) error {
	select {
	case sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// WithRPCLimits runs call as method under the method's rate limit, serialized with every other
// call through c. When call returns a *RateLimitError, the method cools down for RetryAfter
// (capped at MaxRetryAfter) and call runs again; it returns when call returns anything else or
// ctx is done, including while it waits for its turn. call must not use c itself: that would
// wait for the slot it holds.
func WithRPCLimits[T any](
	ctx context.Context,
	c *MutexRPCClient,
	method string,
	call func() (T, error),
) (T, error) {
	var zero T

	methodComp := c.methodComps[method]
	if methodComp == nil {
		return zero, fmt.Errorf("rpc method %s has no configured limit", method)
	}

	// One caller per method at a time, so same-method callers queue behind a cool-down without
	// blocking other methods or holding the client-wide slot.
	if err := acquire(ctx, methodComp.sem); err != nil {
		return zero, err
	}
	defer func() { <-methodComp.sem }()

	for {
		if wait := time.Until(methodComp.cooldownUntil); wait > 0 {
			select {
			case <-ctx.Done():
				return zero, ctx.Err()
			case <-time.After(wait):
			}
		}

		if err := methodComp.limiter.Wait(ctx); err != nil {
			return zero, err
		}

		if err := acquire(ctx, c.callSem); err != nil {
			return zero, err
		}

		// The client-wide slot is released even if call panics.
		result, err := func() (T, error) {
			defer func() { <-c.callSem }()

			return call()
		}()

		var rateLimitErr *RateLimitError
		if !errors.As(err, &rateLimitErr) {
			return result, err
		}

		methodComp.cooldownUntil = time.Now().UTC().Add(min(rateLimitErr.RetryAfter, c.maxRetryAfter))
	}
}
