package provider_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
)

type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

type esploraReq struct {
	Method string
	Path   string
	Body   string
	CType  string
}

type mockEsplora struct {
	*httptest.Server

	mu   sync.Mutex
	reqs []esploraReq
}

func (m *mockEsplora) requests() []esploraReq {
	m.mu.Lock()
	defer m.mu.Unlock()

	return append([]esploraReq(nil), m.reqs...)
}

// newMockEsplora serves handle's answers. handle gets the request and the 1-based request
// number, and returns the status and body.
func newMockEsplora(t *testing.T, handle func(r esploraReq, n int) (int, string)) *mockEsplora {
	t.Helper()

	m := &mockEsplora{}
	m.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)

		req := esploraReq{Method: r.Method, Path: r.URL.EscapedPath(), Body: string(body), CType: r.Header.Get("Content-Type")}

		m.mu.Lock()
		m.reqs = append(m.reqs, req)
		n := len(m.reqs)
		m.mu.Unlock()

		status, respBody := handle(req, n)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, respBody)
	}))

	t.Cleanup(m.Close)

	return m
}

func newTestEsplora(t *testing.T, url string) *provider.EsploraClient {
	t.Helper()

	client, err := provider.NewEsploraClient(provider.EsploraConfig{BaseURL: url, RPS: 1000, Retry: fastRetry})
	require.NoError(t, err)

	return client
}

func TestEsploraConfigValidation(t *testing.T) {
	t.Parallel()

	for name, url := range map[string]string{"empty": "", "no scheme": "mempool.space/api", "ftp": "ftp://x", "no host": "https://"} {
		_, err := provider.NewEsploraClient(provider.EsploraConfig{BaseURL: url})
		require.ErrorIs(t, err, provider.ErrInvalidConfig, name)
	}

	_, err := provider.NewEsploraClient(provider.EsploraConfig{BaseURL: "https://mempool.space/api", RPS: -1})
	require.ErrorIs(t, err, provider.ErrInvalidConfig)

	_, err = provider.NewEsploraClient(provider.EsploraConfig{BaseURL: "https://mempool.space/api/"})
	require.NoError(t, err)
}

func TestEsploraGetUtxos(t *testing.T) {
	t.Parallel()

	txidA, txidB := strings.Repeat("0a", 32), strings.Repeat("0b", 32)
	blockHash := strings.Repeat("0c", 32)

	esplora := newMockEsplora(t, func(r esploraReq, _ int) (int, string) {
		return http.StatusOK, fmt.Sprintf(`[
			{"txid":"%s","vout":0,"status":{"confirmed":true,"block_height":850000,"block_hash":"%s","block_time":1700000000},"value":10000},
			{"txid":"%s","vout":2,"status":{"confirmed":false},"value":546}
		]`, txidA, blockHash, txidB)
	})

	utxos, err := newTestEsplora(t, esplora.URL+"/").GetUtxos(context.Background(), "bc1qexample")
	require.NoError(t, err)
	require.Equal(t, []provider.Utxo{
		{OutPoint: *wire.NewOutPoint(ptr(hashOf(t, txidA)), 0), Value: 10_000, Confirmed: true, BlockHeight: 850_000},
		{OutPoint: *wire.NewOutPoint(ptr(hashOf(t, txidB)), 2), Value: 546},
	}, utxos)

	reqs := esplora.requests()
	require.Len(t, reqs, 1)
	require.Equal(t, http.MethodGet, reqs[0].Method)
	require.Equal(t, "/address/bc1qexample/utxo", reqs[0].Path)
}

func TestEsploraGetUtxosErrors(t *testing.T) {
	t.Parallel()

	esplora := newMockEsplora(t, func(r esploraReq, _ int) (int, string) {
		if strings.Contains(r.Path, "toomany") {
			return http.StatusBadRequest, "Too many unspent transaction outputs (over 500)"
		}

		return http.StatusBadRequest, "Invalid Bitcoin address"
	})
	client := newTestEsplora(t, esplora.URL)

	_, err := client.GetUtxos(context.Background(), "nonsense/../x")
	require.Error(t, err)

	var statusErr *provider.HTTPStatusError
	require.ErrorAs(t, err, &statusErr)
	require.Equal(t, http.StatusBadRequest, statusErr.StatusCode)
	require.Equal(t, "Invalid Bitcoin address", statusErr.Body)

	// 4xx is final: one request, no retry. The address is escaped into one path segment.
	reqs := esplora.requests()
	require.Len(t, reqs, 1)
	require.Equal(t, "/address/nonsense%2F..%2Fx/utxo", reqs[0].Path)
}

func TestEsploraGetTip(t *testing.T) {
	t.Parallel()

	hashA, hashB := strings.Repeat("0a", 32), strings.Repeat("0b", 32)

	t.Run("stable tip", func(t *testing.T) {
		t.Parallel()

		esplora := newMockEsplora(t, func(r esploraReq, _ int) (int, string) {
			if r.Path == "/blocks/tip/height" {
				return http.StatusOK, "850000\n"
			}

			return http.StatusOK, hashA
		})

		tip, err := newTestEsplora(t, esplora.URL).GetTip(context.Background())
		require.NoError(t, err)
		require.Equal(t, provider.Tip{Height: 850_000, Hash: hashOf(t, hashA)}, tip)
		require.Len(t, esplora.requests(), 3)
	})

	t.Run("tip moves between the requests", func(t *testing.T) {
		t.Parallel()

		var hashCalls atomic.Int32

		esplora := newMockEsplora(t, func(r esploraReq, _ int) (int, string) {
			switch r.Path {
			case "/blocks/tip/height":
				return http.StatusOK, "100"
			default:
				// 1st read A, 2nd read B (moved): start over; then B, B.
				if hashCalls.Add(1) == 1 {
					return http.StatusOK, hashA
				}

				return http.StatusOK, hashB
			}
		})

		tip, err := newTestEsplora(t, esplora.URL).GetTip(context.Background())
		require.NoError(t, err)
		require.Equal(t, hashOf(t, hashB), tip.Hash)
	})

	t.Run("bad answers", func(t *testing.T) {
		t.Parallel()

		for name, body := range map[string]string{"height": "abc", "negative": "-5"} {
			esplora := newMockEsplora(t, func(r esploraReq, _ int) (int, string) {
				if r.Path == "/blocks/tip/height" {
					return http.StatusOK, body
				}

				return http.StatusOK, hashA
			})

			_, err := newTestEsplora(t, esplora.URL).GetTip(context.Background())
			require.Error(t, err, name)
		}

		esplora := newMockEsplora(t, func(esploraReq, int) (int, string) { return http.StatusOK, "not-a-hash" })

		_, err := newTestEsplora(t, esplora.URL).GetTip(context.Background())
		require.Error(t, err)
	})
}

func TestEsploraEstimateFeeRate(t *testing.T) {
	t.Parallel()

	const estimates = `{"1":87.882,"2":87.882,"3":50.5,"6":20.25,"12":8.1,"144":2.5,"1008":1.027}`

	for name, tc := range map[string]struct {
		target int
		want   float64
	}{
		"exact":                          {6, 20.25},
		"next block":                     {1, 87.882},
		"between targets uses the lower": {10, 20.25},
		"above all":                      {5000, 1.027},
		"below all":                      {0, 87.882},
		"fractional sat/vB":              {1008, 1.027},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			esplora := newMockEsplora(t, func(r esploraReq, _ int) (int, string) {
				require.Equal(t, "/fee-estimates", r.Path)

				return http.StatusOK, estimates
			})

			rate, err := newTestEsplora(t, esplora.URL).EstimateFeeRate(context.Background(), tc.target)
			require.NoError(t, err)
			require.InDelta(t, tc.want, float64(rate), 1e-9) // already sat/vB: no conversion
		})
	}

	t.Run("empty", func(t *testing.T) {
		t.Parallel()

		esplora := newMockEsplora(t, func(esploraReq, int) (int, string) { return http.StatusOK, `{}` })

		_, err := newTestEsplora(t, esplora.URL).EstimateFeeRate(context.Background(), 2)
		require.ErrorIs(t, err, provider.ErrNoFeeEstimate)
	})

	t.Run("not json", func(t *testing.T) {
		t.Parallel()

		esplora := newMockEsplora(t, func(esploraReq, int) (int, string) { return http.StatusOK, `<html>` })

		_, err := newTestEsplora(t, esplora.URL).EstimateFeeRate(context.Background(), 2)
		require.Error(t, err)
	})
}

func TestEsploraBroadcast(t *testing.T) {
	t.Parallel()

	tx := sampleTx(t, 2, 3)

	t.Run("success", func(t *testing.T) {
		t.Parallel()

		esplora := newMockEsplora(t, func(esploraReq, int) (int, string) { return http.StatusOK, tx.TxHash().String() })

		txid, err := newTestEsplora(t, esplora.URL).Broadcast(context.Background(), tx)
		require.NoError(t, err)
		require.Equal(t, tx.TxHash(), txid)

		reqs := esplora.requests()
		require.Len(t, reqs, 1)
		require.Equal(t, http.MethodPost, reqs[0].Method)
		require.Equal(t, "/tx", reqs[0].Path)
		require.Equal(t, serialize(t, tx), reqs[0].Body)
		require.Equal(t, "text/plain", reqs[0].CType)
	})

	for name, tc := range map[string]struct {
		body string
		want error
	}{
		"in chain":              {"sendrawtransaction RPC error -27: Transaction already in block chain", provider.ErrAlreadyInChain},
		"outputs in utxo set":   {"sendrawtransaction RPC error -27: Transaction outputs already in utxo set", provider.ErrAlreadyInChain},
		"already in mempool":    {`sendrawtransaction RPC error: {"code":-26,"message":"txn-already-in-mempool"}`, provider.ErrAlreadyKnown},
		"already known":         {"sendrawtransaction RPC error -26: txn-already-known", provider.ErrAlreadyKnown},
		"missing inputs":        {"sendrawtransaction RPC error -25: bad-txns-inputs-missingorspent", provider.ErrMissingInputs},
		"missing inputs (json)": {`{"code":-25,"message":"bad-txns-inputs-missingorspent"}`, provider.ErrMissingInputs},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			esplora := newMockEsplora(t, func(esploraReq, int) (int, string) { return http.StatusBadRequest, tc.body })

			_, err := newTestEsplora(t, esplora.URL).Broadcast(context.Background(), tx)
			require.ErrorIs(t, err, tc.want)

			var statusErr *provider.HTTPStatusError
			require.ErrorAs(t, err, &statusErr)
			require.Equal(t, http.StatusBadRequest, statusErr.StatusCode)
			require.Len(t, esplora.requests(), 1, "a rejection is not retried")
		})
	}

	t.Run("other rejection is untyped and not retried", func(t *testing.T) {
		t.Parallel()

		esplora := newMockEsplora(t, func(esploraReq, int) (int, string) {
			return http.StatusBadRequest, "sendrawtransaction RPC error -26: min relay fee not met"
		})

		_, err := newTestEsplora(t, esplora.URL).Broadcast(context.Background(), tx)
		require.Error(t, err)
		require.NotErrorIs(t, err, provider.ErrAlreadyKnown)
		require.Contains(t, err.Error(), "min relay fee not met")
		require.Len(t, esplora.requests(), 1)
	})

	t.Run("server error is retried", func(t *testing.T) {
		t.Parallel()

		esplora := newMockEsplora(t, func(_ esploraReq, n int) (int, string) {
			if n == 1 {
				return http.StatusBadGateway, "upstream down"
			}

			return http.StatusOK, tx.TxHash().String()
		})

		txid, err := newTestEsplora(t, esplora.URL).Broadcast(context.Background(), tx)
		require.NoError(t, err)
		require.Equal(t, tx.TxHash(), txid)
		require.Len(t, esplora.requests(), 2)
	})

	t.Run("garbage response", func(t *testing.T) {
		t.Parallel()

		esplora := newMockEsplora(t, func(esploraReq, int) (int, string) { return http.StatusOK, "ok" })

		_, err := newTestEsplora(t, esplora.URL).Broadcast(context.Background(), tx)
		require.Error(t, err)
	})
}

func TestEsploraGetTxAndStatus(t *testing.T) {
	t.Parallel()

	tx := sampleTx(t, 2, 4)
	txid := tx.TxHash()
	blockHash := strings.Repeat("0e", 32)

	esplora := newMockEsplora(t, func(r esploraReq, _ int) (int, string) {
		switch r.Path {
		case "/tx/" + txid.String() + "/hex":
			return http.StatusOK, serialize(t, tx) + "\n"
		case "/tx/" + txid.String() + "/status":
			return http.StatusOK, fmt.Sprintf(`{"confirmed":true,"block_height":850001,"block_hash":"%s","block_time":1700000500}`, blockHash)
		case "/tx/" + strings.Repeat("11", 32) + "/status":
			return http.StatusOK, `{"confirmed":false}`
		default:
			return http.StatusNotFound, "Transaction not found"
		}
	})
	client := newTestEsplora(t, esplora.URL)
	ctx := context.Background()

	got, err := client.GetTx(ctx, txid)
	require.NoError(t, err)
	require.Equal(t, txid, got.TxHash())

	_, err = client.GetTx(ctx, hashOf(t, strings.Repeat("22", 32)))
	require.ErrorIs(t, err, provider.ErrNotFound)

	status, err := client.GetTxStatus(ctx, txid)
	require.NoError(t, err)
	require.Equal(t, provider.TxStatus{
		State: provider.TxStateConfirmed, BlockHeight: 850_001, BlockHash: hashOf(t, blockHash), BlockTime: 1_700_000_500,
	}, status)

	status, err = client.GetTxStatus(ctx, hashOf(t, strings.Repeat("11", 32)))
	require.NoError(t, err)
	require.Equal(t, provider.TxStatus{State: provider.TxStateMempool}, status)

	status, err = client.GetTxStatus(ctx, hashOf(t, strings.Repeat("22", 32)))
	require.NoError(t, err)
	require.Equal(t, provider.TxStateNotFound, status.State)

	// 404 is final.
	var notFound int

	for _, r := range esplora.requests() {
		if strings.Contains(r.Path, strings.Repeat("22", 32)) {
			notFound++
		}
	}

	require.Equal(t, 2, notFound)
}

func TestEsploraRetries(t *testing.T) {
	t.Parallel()

	t.Run("429 then success", func(t *testing.T) {
		t.Parallel()

		esplora := newMockEsplora(t, func(_ esploraReq, n int) (int, string) {
			if n <= 2 {
				return http.StatusTooManyRequests, "slow down"
			}

			return http.StatusOK, "[]"
		})

		// the default HTTP client of common: rate limited and 429 aware
		client, err := provider.NewEsploraClient(provider.EsploraConfig{BaseURL: esplora.URL, RPS: 100, Retry: fastRetry})
		require.NoError(t, err)

		utxos, err := client.GetUtxos(context.Background(), "bc1q")
		require.NoError(t, err)
		require.Empty(t, utxos)
		require.Len(t, esplora.requests(), 3)
	})

	t.Run("5xx until the attempts are used up", func(t *testing.T) {
		t.Parallel()

		esplora := newMockEsplora(t, func(esploraReq, int) (int, string) { return http.StatusServiceUnavailable, "down" })

		_, err := newTestEsplora(t, esplora.URL).GetUtxos(context.Background(), "bc1q")
		require.ErrorIs(t, err, common.ErrRetryTimeout)

		var statusErr *provider.HTTPStatusError
		require.ErrorAs(t, err, &statusErr)
		require.Equal(t, http.StatusServiceUnavailable, statusErr.StatusCode)
		require.Len(t, esplora.requests(), 3)
	})

	t.Run("4xx is not retried", func(t *testing.T) {
		t.Parallel()

		for _, status := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
			esplora := newMockEsplora(t, func(esploraReq, int) (int, string) { return status, "no" })

			_, err := newTestEsplora(t, esplora.URL).GetUtxos(context.Background(), "bc1q")
			require.Error(t, err)
			require.NotErrorIs(t, err, common.ErrRetryTimeout, status)
			require.Len(t, esplora.requests(), 1, status)
		}
	})

	t.Run("connection error is retried", func(t *testing.T) {
		t.Parallel()

		esplora := newMockEsplora(t, func(esploraReq, int) (int, string) { return http.StatusOK, "[]" })
		url := esplora.URL

		esplora.Close()

		_, err := newTestEsplora(t, url+"/key-in-the-url").GetUtxos(context.Background(), "bc1q")
		require.ErrorIs(t, err, common.ErrRetryTimeout)
		require.NotContains(t, err.Error(), "key-in-the-url")
	})
}

func TestEsploraContext(t *testing.T) {
	t.Parallel()

	t.Run("cancel", func(t *testing.T) {
		t.Parallel()

		var calls atomic.Int32

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			cancel() // the cancellation happens while the request is in flight

			<-r.Context().Done()
		}))
		t.Cleanup(srv.Close)

		_, err := newTestEsplora(t, srv.URL).GetUtxos(ctx, "bc1q")

		require.ErrorIs(t, err, context.Canceled)
		require.NotErrorIs(t, err, common.ErrRetryTimeout)
		require.EqualValues(t, 1, calls.Load())
	})

	t.Run("cancelled during the pause between attempts", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		esplora := newMockEsplora(t, func(esploraReq, int) (int, string) { return http.StatusServiceUnavailable, "down" })

		// The retry loop logs the failed attempt right before it pauses: cancelling from the
		// log sink puts the cancellation exactly into the pause.
		sink := writerFunc(func(p []byte) (int, error) {
			cancel()

			return len(p), nil
		})

		client, err := provider.NewEsploraClient(provider.EsploraConfig{
			BaseURL: esplora.URL, RPS: 1000,
			Retry:  provider.RetryConfig{Timeout: time.Second, RetryCount: 5, RetryWait: time.Minute},
			Logger: hclog.New(&hclog.LoggerOptions{Output: sink, Level: hclog.Info}),
		})
		require.NoError(t, err)

		start := time.Now().UTC()
		_, err = client.GetUtxos(ctx, "bc1q")

		require.ErrorIs(t, err, context.Canceled)
		require.Less(t, time.Since(start), 30*time.Second, "the minute-long pause was cut short")
		require.Len(t, esplora.requests(), 1)
	})

	t.Run("attempt timeout", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		t.Cleanup(srv.Close)

		client, err := provider.NewEsploraClient(provider.EsploraConfig{
			BaseURL: srv.URL, RPS: 1000,
			Retry: provider.RetryConfig{Timeout: 50 * time.Millisecond, RetryCount: 2, RetryWait: time.Millisecond},
		})
		require.NoError(t, err)

		_, err = client.GetUtxos(context.Background(), "bc1q")
		require.ErrorIs(t, err, common.ErrRetryTimeout)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})
}

func TestEsploraDefaultClientIsRateLimited(t *testing.T) {
	t.Parallel()

	esplora := newMockEsplora(t, func(esploraReq, int) (int, string) { return http.StatusOK, "[]" })

	client, err := provider.NewEsploraClient(provider.EsploraConfig{BaseURL: esplora.URL, RPS: 10, Retry: fastRetry})
	require.NoError(t, err)

	start := time.Now().UTC()

	for range 4 {
		_, err = client.GetUtxos(context.Background(), "bc1q")
		require.NoError(t, err)
	}

	require.GreaterOrEqual(t, time.Since(start), 250*time.Millisecond)
	require.Len(t, esplora.requests(), 4)
}

func TestEsploraWaitsForTheRateLimiterAcrossAttempts(t *testing.T) {
	t.Parallel()

	esplora := newMockEsplora(t, func(esploraReq, int) (int, string) { return http.StatusOK, "[]" })

	// 1 request/s: the second request must wait about 1s for the limiter, longer than the 600ms
	// an attempt has, so its first attempt fails inside the client. The retry comes 700ms later,
	// when 300ms are left to wait, which fits.
	client, err := provider.NewEsploraClient(provider.EsploraConfig{
		BaseURL: esplora.URL, RPS: 1,
		Retry: provider.RetryConfig{Timeout: 600 * time.Millisecond, RetryCount: 3, RetryWait: 700 * time.Millisecond},
	})
	require.NoError(t, err)

	_, err = client.GetUtxos(context.Background(), "bc1q")
	require.NoError(t, err)

	_, err = client.GetUtxos(context.Background(), "bc1q")
	require.NoError(t, err)
	require.Len(t, esplora.requests(), 2)
}

// The limiter's "cannot fit into the deadline" is its own, retryable condition and nothing was
// sent: with a single attempt it comes back as common.ErrRateLimitWait.
func TestEsploraRateLimiterWaitIsTyped(t *testing.T) {
	t.Parallel()

	esplora := newMockEsplora(t, func(esploraReq, int) (int, string) { return http.StatusOK, "[]" })

	client, err := provider.NewEsploraClient(provider.EsploraConfig{
		BaseURL: esplora.URL, RPS: 1,
		Retry: provider.RetryConfig{Timeout: 100 * time.Millisecond, RetryCount: 1, RetryWait: time.Millisecond},
	})
	require.NoError(t, err)

	_, err = client.GetUtxos(context.Background(), "bc1q")
	require.NoError(t, err)

	_, err = client.GetUtxos(context.Background(), "bc1q")
	require.ErrorIs(t, err, common.ErrRateLimitWait)
	require.Len(t, esplora.requests(), 1, "the second request was never sent")
}
