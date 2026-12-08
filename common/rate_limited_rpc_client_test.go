package common

import (
	"bytes"
	"context"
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

	batch, err := http.NewRequest(http.MethodPost, "http://node/SECRETKEY", strings.NewReader(`[{"method":"getblockhash"},{"method":"getblock"}]`))
	require.NoError(t, err)

	batch.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(`[{"method":"getblockhash"},{"method":"getblock"}]`)), nil
	}
	assert.Equal(t, "getblockhash,getblock", requestLogName(batch))

	// The body must still be readable after the method name was taken from it.
	var buf bytes.Buffer

	_, err = buf.ReadFrom(rpc.Body)
	require.NoError(t, err)
	assert.JSONEq(t, `{"method":"getblock"}`, buf.String())
}

func TestRateLimitedTransportWaitError(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()

	client := &http.Client{Transport: NewRateLimitedTransport(nil, 1)} // one request per second

	do := func(ctx context.Context) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
		require.NoError(t, err)

		resp, err := client.Do(req)
		if err == nil {
			resp.Body.Close()
		}

		return err
	}

	require.NoError(t, do(context.Background())) // takes the only token

	// The next request needs about a second; with 50ms left the limiter refuses at once.
	short, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	err := do(short)
	require.ErrorIs(t, err, ErrRateLimitWait)
	require.NotErrorIs(t, err, context.DeadlineExceeded)

	// A context that is cancelled while waiting is the context's error, not a limiter condition.
	cancelled, cancel2 := context.WithCancel(context.Background())
	cancel2()

	err = do(cancelled)
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, ErrRateLimitWait)
}
