package provider

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/hashicorp/go-hclog"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/common"
)

const (
	defaultTimeout    = 30 * time.Second
	defaultRetryCount = 3
	defaultRetryWait  = time.Second
)

// RetryConfig is how a backend runs a call: how long one attempt may take and how often a
// failed call is tried again. The zero value means the defaults.
type RetryConfig struct {
	// Timeout bounds one attempt (not the whole call). Default 30s.
	Timeout time.Duration `json:"timeout"`
	// RetryCount is the most attempts a call makes. Default 3; 1 means no retry.
	RetryCount int `json:"retryCount"`
	// RetryWait is the pause between attempts. Default 1s.
	RetryWait time.Duration `json:"retryWait"`
}

func (c RetryConfig) withDefaults() RetryConfig {
	if c.Timeout <= 0 {
		c.Timeout = defaultTimeout
	}

	if c.RetryCount <= 0 {
		c.RetryCount = defaultRetryCount
	}

	if c.RetryWait <= 0 {
		c.RetryWait = defaultRetryWait
	}

	return c
}

// withRetry runs call through common.ExecuteWithRetry. Every attempt gets its own timeout, and
// only transient failures (see isRetryable) are tried again; typed rejections such as
// ErrAlreadyKnown, 4xx responses and RPC errors end the call at once. When the attempts are
// used up the error wraps common.ErrRetryTimeout and the last failure. Cancelling ctx ends the
// call with ctx's error.
func withRetry[T any](
	ctx context.Context, cfg RetryConfig, logger hclog.Logger, call func(context.Context) (T, error),
) (T, error) {
	var lastErr error

	result, err := common.ExecuteWithRetry(ctx,
		func(ctx context.Context) (T, error) {
			attemptCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
			defer cancel()

			res, err := call(attemptCtx)
			lastErr = err

			return res, err
		},
		common.WithRetryCount(cfg.RetryCount),
		common.WithRetryWaitTime(cfg.RetryWait),
		common.WithLogger(logger),
		common.WithIsRetryableError(func(err error) bool {
			// ctx is the caller's: once it is done there is nothing to retry. An attempt that
			// only hit its own timeout is retryable.
			return ctx.Err() == nil && isRetryable(err)
		}),
	)
	if errors.Is(err, common.ErrRetryTimeout) && lastErr != nil {
		return result, fmt.Errorf("%w: %w", err, lastErr)
	}

	return result, err
}

// permanentError marks an error that must end the retry loop although its cause alone would be
// retried, such as a timed-out scan that was aborted.
type permanentError struct{ err error }

func (e *permanentError) Error() string { return e.err.Error() }
func (e *permanentError) Unwrap() error { return e.err }

// isRetryable reports whether a failed attempt is worth repeating: transport failures and
// timeouts, 408/429/5xx responses, a node that is warming up and a scan that has to wait.
func isRetryable(err error) bool {
	var (
		statusErr *HTTPStatusError
		permanent *permanentError
	)

	switch {
	case err == nil, errors.Is(err, context.Canceled), errors.As(err, &permanent):
		return false
	case strings.Contains(err.Error(), "would exceed context deadline"):
		// the client-side rate limiter could not fit the request into this attempt's time
		return true
	case errors.Is(err, common.ErrRetryTryAgain), errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, ErrNodeWarmingUp), errors.Is(err, ErrScanInProgress):
		return true
	case errors.As(err, &statusErr):
		return retryableStatus(statusErr.StatusCode)
	}

	var netErr net.Error

	return errors.As(err, &netErr)
}
