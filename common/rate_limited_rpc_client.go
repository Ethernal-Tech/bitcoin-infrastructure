package common

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/hashicorp/go-hclog"
	"go.uber.org/ratelimit"
)

// Adapted from solana-infrastructure/common/rate_limited_rpc_client.go. The Solana version wraps
// the solana-go JSON-RPC client; Bitcoin third-party backends are either JSON-RPC (hosted
// bitcoind) or REST (Esplora, mempool.space), so here the limit and the 429 logging live in an
// http.RoundTripper that any client can use.

// RateLimitLoggingTransport is an http.RoundTripper that logs the rate-limit response headers
// whenever the server responds with 429 Too Many Requests. RPC and REST clients usually reduce a
// 429 to an error that has lost the headers, so they are captured here, at the transport level.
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
		"method", RequestMethodName(req),
		"host", req.URL.Host,
		"limit", h.Get("X-Ratelimit-Limit"),
		"remaining", h.Get("X-Ratelimit-Remaining"),
		"reset", h.Get("X-Ratelimit-Reset"),
		"retryAfter", h.Get("Retry-After"),
	)

	// Close this socket instead of returning it to the pool, so a rate-limit storm does not
	// accumulate connections.
	resp.Header.Set("Connection", "close")
	resp.Close = true

	return resp, nil
}

// RequestMethodName names the call a request makes, for logs and per-method limits: the
// JSON-RPC method(s) for a JSON-RPC POST, otherwise "<HTTP method> <URL path>" (REST).
func RequestMethodName(req *http.Request) string {
	if req.Method == http.MethodPost {
		if method := jsonRPCMethodFromRequest(req); method != "" {
			return method
		}
	}

	return req.Method + " " + req.URL.Path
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
// requests-per-second limiter lets it through.
type RateLimitedTransport struct {
	base    http.RoundTripper
	limiter ratelimit.Limiter
}

// NewRateLimitedTransport wraps base (http.DefaultTransport when nil) with a global limit of rps
// requests per second.
func NewRateLimitedTransport(base http.RoundTripper, rps int) *RateLimitedTransport {
	if base == nil {
		base = http.DefaultTransport
	}

	return &RateLimitedTransport{
		base:    base,
		limiter: ratelimit.New(rps),
	}
}

func (t *RateLimitedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.limiter.Take()

	return t.base.RoundTrip(req)
}

const (
	// Fail fast so indexer routines do not block for long when a node goes dark.
	defaultHTTPTimeout         = 15 * time.Second
	defaultHTTPKeepAlive       = 30 * time.Second
	defaultMaxIdleConnsPerHost = 100
)

// newRPCHTTPTransport builds the HTTP transport every third-party client uses.
func newRPCHTTPTransport() *http.Transport {
	return &http.Transport{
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
		ResponseHeaderTimeout: 10 * time.Second,
	}
}

// NewRateLimitedHTTPClient returns an HTTP client for a third-party API: at most rps requests
// per second across all calls, and every 429 logged with its rate-limit headers. A nil logger
// falls back to hclog.Default().
func NewRateLimitedHTTPClient(rps int, logger hclog.Logger) *http.Client {
	return &http.Client{
		Timeout: defaultHTTPTimeout,
		Transport: &RateLimitLoggingTransport{
			Base:   NewRateLimitedTransport(newRPCHTTPTransport(), rps),
			Logger: logger,
		},
	}
}
