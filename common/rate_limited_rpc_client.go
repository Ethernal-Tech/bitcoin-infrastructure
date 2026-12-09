package common

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/hashicorp/go-hclog"
	"golang.org/x/time/rate"
)

// Adapted from solana-infrastructure/common/rate_limited_rpc_client.go. The Solana version wraps
// the solana-go JSON-RPC client; Bitcoin third-party backends are either JSON-RPC (hosted
// bitcoind) or REST (Esplora, mempool.space), so here the limit and the 429 logging live in an
// http.RoundTripper that any client can use.

// RateLimitLoggingTransport is an http.RoundTripper that logs the rate-limit response headers
// whenever the server responds with 429 Too Many Requests. RPC and REST clients usually reduce a
// 429 to an error that has lost the headers, so they are captured here, at the transport level.
//
// The report names the request without its URL path or query, which can carry an API key: the
// JSON-RPC method(s), else the route label set with WithRouteLabel, else only the HTTP method (a
// GET without a label logs just "GET").
type RateLimitLoggingTransport struct {
	// Base is the underlying transport. http.DefaultTransport is used when nil.
	Base http.RoundTripper
	// Logger used for 429 reports. hclog.Default() is used when nil.
	Logger hclog.Logger
}

func (t *RateLimitLoggingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.Base
	if base == nil {
		base = http.DefaultTransport
	}

	resp, err := base.RoundTrip(req)
	if err != nil || resp.StatusCode != http.StatusTooManyRequests {
		return resp, err
	}

	logger := t.Logger
	if logger == nil {
		logger = hclog.Default()
	}

	h := resp.Header
	logger.Warn("request rate limited (429)",
		"method", requestLogName(req),
		"host", req.URL.Host,
		"limit", h.Get("X-Ratelimit-Limit"),
		"remaining", h.Get("X-Ratelimit-Remaining"),
		"reset", h.Get("X-Ratelimit-Reset"),
		"retryAfter", h.Get("Retry-After"),
	)

	return resp, nil
}

type routeLabelKey struct{}

// WithRouteLabel returns a context that names the route of the requests made with it, such as
// "GET /address/:addr/utxo". The 429 report logs the label instead of the URL path: the path of
// a hosted API usually carries the API key.
func WithRouteLabel(ctx context.Context, label string) context.Context {
	return context.WithValue(ctx, routeLabelKey{}, label)
}

// requestLogName names a request for the 429 report without ever including the URL path or
// query, which can hold credentials: the JSON-RPC method(s), else the route label the caller
// set with WithRouteLabel, else only the HTTP method.
func requestLogName(req *http.Request) string {
	if req.Method == http.MethodPost {
		if method := jsonRPCMethodFromRequest(req); method != "" {
			return method
		}
	}

	if label, ok := req.Context().Value(routeLabelKey{}).(string); ok && label != "" {
		return label
	}

	return req.Method
}

// jsonRPCMethodFromRequest extracts the JSON-RPC method name(s) from the request body without
// consuming it (req.GetBody replays it). Returns "" when the body cannot be re-read or parsed.
func jsonRPCMethodFromRequest(req *http.Request) string {
	if req.GetBody == nil {
		return ""
	}

	body, err := req.GetBody()
	if err != nil {
		return ""
	}
	defer body.Close()

	raw, err := io.ReadAll(io.LimitReader(body, 64*1024))
	if err != nil {
		return ""
	}

	var single struct {
		Method string `json:"method"`
	}

	if err := json.Unmarshal(raw, &single); err == nil && single.Method != "" {
		return single.Method
	}

	// Batch requests carry an array of JSON-RPC calls.
	var batch []struct {
		Method string `json:"method"`
	}

	if err := json.Unmarshal(raw, &batch); err == nil && len(batch) > 0 {
		methods := make([]string, 0, len(batch))
		for _, r := range batch {
			methods = append(methods, r.Method)
		}

		return strings.Join(methods, ",")
	}

	return ""
}

// RateLimitedTransport is an http.RoundTripper that holds every request until a global
// requests-per-second limiter lets it through, or the request's context ends.
type RateLimitedTransport struct {
	base    http.RoundTripper
	limiter *rate.Limiter
}

// NewRateLimitedTransport wraps base (http.DefaultTransport when nil) with a global limit of rps
// requests per second.
func NewRateLimitedTransport(base http.RoundTripper, rps int) *RateLimitedTransport {
	if base == nil {
		base = http.DefaultTransport
	}

	return &RateLimitedTransport{
		base:    base,
		limiter: rate.NewLimiter(rate.Limit(rps), 1),
	}
}

// ErrRateLimitWait is wrapped by the error of a request that the rate limiter could not let
// through before the request's context deadline: the wait would have been longer than the time
// left. It is a client-side condition and nothing was sent; a retry with a fresh deadline can
// succeed. A context that ends while waiting returns the context's error instead.
var ErrRateLimitWait = errors.New("rate limiter wait exceeds the context deadline")

func (t *RateLimitedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := t.limiter.Wait(req.Context()); err != nil {
		if req.Context().Err() != nil {
			return nil, err
		}

		// rate.Limiter.Wait gives a plain error when the wait cannot fit into the deadline.
		return nil, fmt.Errorf("%w: %w", ErrRateLimitWait, err)
	}

	return t.base.RoundTrip(req)
}

const (
	// Fail fast so indexer routines do not block for long when a node goes dark.
	defaultHTTPTimeout           = 15 * time.Second
	defaultHTTPKeepAlive         = 30 * time.Second
	defaultMaxIdleConnsPerHost   = 100
	defaultResponseHeaderTimeout = 10 * time.Second
)

// newRPCHTTPTransport builds the HTTP transport every third-party client uses.
func newRPCHTTPTransport(tlsCfg *tls.Config, responseHeaderTimeout time.Duration) *http.Transport {
	return &http.Transport{
		TLSClientConfig:     tlsCfg,
		IdleConnTimeout:     defaultHTTPTimeout,
		MaxIdleConns:        defaultMaxIdleConnsPerHost,
		MaxConnsPerHost:     defaultMaxIdleConnsPerHost,
		MaxIdleConnsPerHost: defaultMaxIdleConnsPerHost,
		Proxy:               http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   defaultHTTPTimeout,
			KeepAlive: defaultHTTPKeepAlive,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: responseHeaderTimeout,
	}
}

// NewRateLimitedHTTPClient returns an HTTP client for a third-party API: at most rps requests
// per second across all calls, and every 429 logged with its rate-limit headers. A nil logger
// falls back to hclog.Default().
func NewRateLimitedHTTPClient(rps int, logger hclog.Logger) *http.Client {
	return &http.Client{
		Timeout: defaultHTTPTimeout,
		Transport: &RateLimitLoggingTransport{
			Base:   NewRateLimitedTransport(newRPCHTTPTransport(nil, defaultResponseHeaderTimeout), rps),
			Logger: logger,
		},
	}
}

// NewHTTPClient is NewRateLimitedHTTPClient with the settings a backend that sets its own
// per-attempt timeouts needs: tlsCfg for the connection (nil for the defaults), a client-wide
// timeout (0 for none, the caller's contexts then bound every request) and no limit when
// rps <= 0. Redirects are not followed: the 3xx response is returned, so credentials are never
// sent to another host. Every 429 is logged without the URL path.
func NewHTTPClient(rps int, tlsCfg *tls.Config, timeout time.Duration, logger hclog.Logger) *http.Client {
	var base http.RoundTripper = newRPCHTTPTransport(tlsCfg, timeout)
	if rps > 0 {
		base = NewRateLimitedTransport(base, rps)
	}

	return &http.Client{
		Timeout:       timeout,
		Transport:     &RateLimitLoggingTransport{Base: base, Logger: logger},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}
