package common

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRequestMethodName(t *testing.T) {
	t.Parallel()

	newPost := func(body string) *http.Request {
		req, err := http.NewRequest(http.MethodPost, "http://node/wallet/w", strings.NewReader(body))
		require.NoError(t, err)

		return req
	}

	assert.Equal(t, "getblock", RequestMethodName(newPost(`{"jsonrpc":"1.0","method":"getblock","params":[]}`)))
	assert.Equal(t, "getblockhash,getblock",
		RequestMethodName(newPost(`[{"method":"getblockhash"},{"method":"getblock"}]`)))
	assert.Equal(t, "POST /wallet/w", RequestMethodName(newPost(`not json`)))

	get, err := http.NewRequest(http.MethodGet, "https://mempool.space/api/blocks/tip/height", nil)
	require.NoError(t, err)
	assert.Equal(t, "GET /api/blocks/tip/height", RequestMethodName(get))

	// The body must still be readable after the method name was taken from it.
	req := newPost(`{"method":"getblock"}`)
	_ = RequestMethodName(req)

	var buf bytes.Buffer

	_, err = buf.ReadFrom(req.Body)
	require.NoError(t, err)
	assert.JSONEq(t, `{"method":"getblock"}`, buf.String())
}

func TestRateLimitLoggingTransportLogs429(t *testing.T) {
	t.Parallel()

	var status atomic.Int32

	status.Store(http.StatusTooManyRequests)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "2")
		w.Header().Set("X-Ratelimit-Remaining", "0")
		w.WriteHeader(int(status.Load()))
	}))
	defer server.Close()

	var logs bytes.Buffer

	client := &http.Client{Transport: &RateLimitLoggingTransport{
		Logger: hclog.New(&hclog.LoggerOptions{Output: &logs}),
	}}

	resp, err := client.Post(server.URL, "application/json", strings.NewReader(`{"method":"estimatesmartfee"}`))
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
	assert.Contains(t, logs.String(), "request rate limited (429)")
	assert.Contains(t, logs.String(), "method=estimatesmartfee")
	assert.Contains(t, logs.String(), "retryAfter=2")
	assert.Contains(t, logs.String(), "remaining=0")

	logs.Reset()

	status.Store(http.StatusOK)

	resp, err = client.Get(server.URL)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Empty(t, logs.String(), "only 429 responses are logged")
}

func TestNewRateLimitedHTTPClient(t *testing.T) {
	t.Parallel()

	var requests atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)

		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client := NewRateLimitedHTTPClient(20, hclog.NewNullLogger())
	start := time.Now().UTC()

	for range 5 {
		resp, err := client.Get(server.URL)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
	}

	// 20 rps: one request every 50ms, so five requests take at least 4 intervals.
	assert.GreaterOrEqual(t, time.Since(start), 190*time.Millisecond)
	assert.Equal(t, int32(5), requests.Load())
}

func TestRequestLogNameNeverHasThePath(t *testing.T) {
	t.Parallel()

	get, err := http.NewRequest(http.MethodGet, "https://host.example/v1/SECRETKEY/api/blocks/tip/height?k=SECRETKEY", nil)
	require.NoError(t, err)
	assert.Equal(t, "GET", requestLogName(get))

	labelled := get.WithContext(WithRouteLabel(get.Context(), "GET /blocks/tip/height"))
	assert.Equal(t, "GET /blocks/tip/height", requestLogName(labelled))

	badPost, err := http.NewRequest(http.MethodPost, "http://node/wallet/SECRETKEY", strings.NewReader("not json"))
	require.NoError(t, err)
	assert.Equal(t, "POST", requestLogName(badPost))

	rpc, err := http.NewRequest(http.MethodPost, "http://node/SECRETKEY", strings.NewReader(`{"method":"getblock"}`))
	require.NoError(t, err)

	rpc.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(`{"method":"getblock"}`)), nil }
	assert.Equal(t, "getblock", requestLogName(rpc))
}
