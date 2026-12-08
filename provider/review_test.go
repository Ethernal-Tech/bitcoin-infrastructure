package provider_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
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

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
)

// syncBuffer is a log sink that can be read while the logger writes.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

func TestEsploraRateLimitLogHasNoURLPath(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)

			return
		}

		_, _ = io.WriteString(w, "[]")
	}))
	t.Cleanup(srv.Close)

	logs := &syncBuffer{}
	logger := hclog.New(&hclog.LoggerOptions{Output: logs, Level: hclog.Debug})

	// the default HTTP client of the backend, with an API key in the base URL path
	client, err := provider.NewEsploraClient(provider.EsploraConfig{
		BaseURL: srv.URL + "/v1/SECRETKEY123/api", RPS: 100, Retry: fastRetry, Logger: logger,
	})
	require.NoError(t, err)

	_, err = client.GetUtxos(context.Background(), "bc1qsomeaddress")
	require.NoError(t, err)

	out := logs.String()
	require.Contains(t, out, "request rate limited (429)")
	require.Contains(t, out, "GET /address/:addr/utxo")
	require.NotContains(t, out, "SECRETKEY123")
	require.NotContains(t, out, "bc1qsomeaddress")
}

func TestEsploraErrorsDoNotLeakKey(t *testing.T) {
	t.Parallel()

	for name, status := range map[string]int{"server error": http.StatusServiceUnavailable, "client error": http.StatusBadRequest} {
		esplora := newMockEsplora(t, func(esploraReq, int) (int, string) { return status, "no" })

		_, err := newTestEsplora(t, esplora.URL+"/SECRETKEY123/api").GetUtxos(context.Background(), "bc1q")
		require.Error(t, err, name)
		require.NotContains(t, err.Error(), "SECRETKEY123", name)
	}
}

func TestEsploraGetTxChecksTxid(t *testing.T) {
	t.Parallel()

	asked, other := sampleTx(t, 2, 4), sampleTx(t, 2, 5)
	esplora := newMockEsplora(t, func(esploraReq, int) (int, string) { return http.StatusOK, serialize(t, other) })

	_, err := newTestEsplora(t, esplora.URL).GetTx(context.Background(), asked.TxHash())
	require.ErrorIs(t, err, provider.ErrInvalidResponse)
}

func TestBroadcastChecksReturnedTxid(t *testing.T) {
	t.Parallel()

	tx, other := sampleTx(t, 2, 1), sampleTx(t, 2, 2)

	esplora := newMockEsplora(t, func(esploraReq, int) (int, string) { return http.StatusOK, other.TxHash().String() })

	txid, err := newTestEsplora(t, esplora.URL).Broadcast(context.Background(), tx)
	require.ErrorIs(t, err, provider.ErrInvalidResponse)
	require.Zero(t, txid)

	node := newMockNode(t, func(rpcCall, int) rpcReply { return result(other.TxHash().String()) })

	txid, err = newTestBitcoind(t, node.URL).Broadcast(context.Background(), tx)
	require.ErrorIs(t, err, provider.ErrInvalidResponse)
	require.Zero(t, txid)
}

func TestBroadcastAlreadyThereReturnsLocalTxid(t *testing.T) {
	t.Parallel()

	tx := sampleTx(t, 2, 1)

	for name, tc := range map[string]struct {
		message string
		want    error
	}{
		"in chain": {"Transaction outputs already in utxo set", provider.ErrAlreadyInChain},
		"known":    {"txn-already-known", provider.ErrAlreadyKnown},
	} {
		node := newMockNode(t, func(rpcCall, int) rpcReply { return rpcErr(-26, tc.message) })

		txid, err := newTestBitcoind(t, node.URL).Broadcast(context.Background(), tx)
		require.ErrorIs(t, err, tc.want, name)
		require.Equal(t, tx.TxHash(), txid, name)

		esplora := newMockEsplora(t, func(esploraReq, int) (int, string) { return http.StatusBadRequest, tc.message })

		txid, err = newTestEsplora(t, esplora.URL).Broadcast(context.Background(), tx)
		require.ErrorIs(t, err, tc.want, name)
		require.Equal(t, tx.TxHash(), txid, name)
	}

	// Other rejections come with no txid.
	node := newMockNode(t, func(rpcCall, int) rpcReply { return rpcErr(-25, "bad-txns-inputs-missingorspent") })

	txid, err := newTestBitcoind(t, node.URL).Broadcast(context.Background(), tx)
	require.ErrorIs(t, err, provider.ErrMissingInputs)
	require.Zero(t, txid)
}

func TestBitcoindScanTimeoutAbortsTheScan(t *testing.T) {
	t.Parallel()

	var (
		mu      sync.Mutex
		methods []string
		scans   int
	)

	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}

		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))

		mu.Lock()

		methods = append(methods, req.Method+" "+string(req.Params[0]))
		isStart := string(req.Params[0]) == `"start"`

		if isStart {
			scans++
		}
		mu.Unlock()

		if isStart {
			select { // the scan runs until the client gives up
			case <-r.Context().Done():
			case <-release:
			}

			return
		}

		_, _ = io.WriteString(w, `{"result":true,"error":null}`)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })

	client, err := provider.NewBitcoindClient(provider.BitcoindConfig{
		URL:         srv.URL,
		ScanTimeout: 150 * time.Millisecond,
		// the other calls have a much shorter timeout, and a retry would be possible
		Retry: provider.RetryConfig{Timeout: 20 * time.Millisecond, RetryCount: 3, RetryWait: time.Millisecond},
	})
	require.NoError(t, err)

	_, err = client.GetUtxos(context.Background(), "bc1qexample")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NotErrorIs(t, err, provider.ErrScanInProgress)

	mu.Lock()
	defer mu.Unlock()

	require.Equal(t, 1, scans, "a timed-out scan is not started again")
	require.Equal(t, []string{`scantxoutset "start"`, `scantxoutset "abort"`}, methods)
}

func TestBitcoindScanCancelAbortsTheScan(t *testing.T) {
	t.Parallel()

	var aborted atomic.Bool

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Params []json.RawMessage `json:"params"`
		}

		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))

		if string(req.Params[0]) == `"abort"` {
			aborted.Store(true)

			_, _ = io.WriteString(w, `{"result":true,"error":null}`)

			return
		}

		cancel() // the caller gives up while the node is scanning

		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)

	_, err := newTestBitcoind(t, srv.URL).GetUtxos(ctx, "bc1qexample")
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, aborted.Load(), "scantxoutset abort was sent although the context was cancelled")
}

func TestBitcoindScanUsesItsOwnTimeout(t *testing.T) {
	t.Parallel()

	// An answer slower than the per-attempt timeout of other calls, within the scan timeout.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)

		time.Sleep(200 * time.Millisecond)

		_, _ = io.WriteString(w, `{"result":{"success":true,"unspents":[]},"error":null}`)
	}))
	t.Cleanup(srv.Close)

	client, err := provider.NewBitcoindClient(provider.BitcoindConfig{
		URL:         srv.URL,
		ScanTimeout: 5 * time.Second,
		Retry:       provider.RetryConfig{Timeout: 50 * time.Millisecond, RetryCount: 1, RetryWait: time.Millisecond},
	})
	require.NoError(t, err)

	utxos, err := client.GetUtxos(context.Background(), "bc1qexample")
	require.NoError(t, err)
	require.Empty(t, utxos)

	_, err = client.GetBestBlockHash(context.Background()) // a normal call still has the short timeout
	require.Error(t, err)
}

func TestAmountBounds(t *testing.T) {
	t.Parallel()

	t.Run("esplora utxo value", func(t *testing.T) {
		t.Parallel()

		for name, value := range map[string]int64{"negative": -1, "above supply": 2_100_000_000_000_001} {
			esplora := newMockEsplora(t, func(esploraReq, int) (int, string) {
				return http.StatusOK, fmt.Sprintf(`[{"txid":"%s","vout":0,"status":{"confirmed":false},"value":%d}]`,
					strings.Repeat("0a", 32), value)
			})

			_, err := newTestEsplora(t, esplora.URL).GetUtxos(context.Background(), "bc1q")
			require.ErrorIs(t, err, provider.ErrInvalidResponse, name)
		}

		esplora := newMockEsplora(t, func(esploraReq, int) (int, string) {
			return http.StatusOK, fmt.Sprintf(`[{"txid":"%s","vout":0,"status":{"confirmed":false},"value":2100000000000000}]`,
				strings.Repeat("0a", 32))
		})

		utxos, err := newTestEsplora(t, esplora.URL).GetUtxos(context.Background(), "bc1q")
		require.NoError(t, err)
		require.EqualValues(t, 2_100_000_000_000_000, utxos[0].Value)
	})

	t.Run("bitcoind amounts", func(t *testing.T) {
		t.Parallel()

		node := newMockNode(t, func(rpcCall, int) rpcReply {
			return result(map[string]any{"success": true, "unspents": []any{
				map[string]any{"txid": strings.Repeat("0c", 32), "vout": 0, "amount": json.RawMessage("21000000.00000001")},
			}})
		})

		_, err := newTestBitcoind(t, node.URL).GetUtxos(context.Background(), "bc1qexample")
		require.ErrorIs(t, err, provider.ErrInvalidResponse)
	})

	t.Run("bitcoind fee rate above the cap", func(t *testing.T) {
		t.Parallel()

		// 0.1 BTC/kvB is 10,000 sat/vB: at the cap, fine; 0.10000001 is above it.
		for feeRate, ok := range map[string]bool{"0.10000000": true, "0.10000001": false, "21": false} {
			node := newMockNode(t, func(rpcCall, int) rpcReply {
				return result(map[string]any{"feerate": json.RawMessage(feeRate), "blocks": 2})
			})

			_, err := newTestBitcoind(t, node.URL).EstimateFeeRate(context.Background(), 2)
			if ok {
				require.NoError(t, err, feeRate)
			} else {
				require.ErrorIs(t, err, provider.ErrInvalidResponse, feeRate)
			}
		}
	})

	t.Run("configurable cap", func(t *testing.T) {
		t.Parallel()

		node := newMockNode(t, func(rpcCall, int) rpcReply {
			return result(map[string]any{"feerate": json.RawMessage("0.00100000"), "blocks": 2}) // 100 sat/vB
		})

		client, err := provider.NewBitcoindClient(provider.BitcoindConfig{URL: node.URL, MaxFeeRate: 50, Retry: fastRetry})
		require.NoError(t, err)

		_, err = client.EstimateFeeRate(context.Background(), 2)
		require.ErrorIs(t, err, provider.ErrInvalidResponse)

		client, err = provider.NewBitcoindClient(provider.BitcoindConfig{URL: node.URL, MaxFeeRate: 150, Retry: fastRetry})
		require.NoError(t, err)

		rate, err := client.EstimateFeeRate(context.Background(), 2)
		require.NoError(t, err)
		require.InDelta(t, 100, float64(rate), 1e-9)
	})

	t.Run("effective fee rate of a package", func(t *testing.T) {
		t.Parallel()

		tx := sampleTx(t, 3, 1)
		node := newMockNode(t, func(rpcCall, int) rpcReply {
			return result([]any{map[string]any{
				"txid": tx.TxHash().String(), "allowed": true,
				"fees": map[string]any{"base": json.RawMessage("0.00001"), "effective-feerate": json.RawMessage("5")},
			}})
		})

		_, err := newTestBitcoind(t, node.URL).TestMempoolAccept(context.Background(), tx)
		require.ErrorIs(t, err, provider.ErrInvalidResponse)
	})

	t.Run("esplora fee rate", func(t *testing.T) {
		t.Parallel()

		for body, ok := range map[string]bool{`{"2":10000}`: true, `{"2":10000.5}`: false, `{"2":1e9}`: false} {
			esplora := newMockEsplora(t, func(esploraReq, int) (int, string) { return http.StatusOK, body })

			_, err := newTestEsplora(t, esplora.URL).EstimateFeeRate(context.Background(), 2)
			if ok {
				require.NoError(t, err, body)
			} else {
				require.ErrorIs(t, err, provider.ErrInvalidResponse, body)
			}
		}

		esplora := newMockEsplora(t, func(esploraReq, int) (int, string) { return http.StatusOK, `{"2":100}` })

		client, err := provider.NewEsploraClient(
			provider.EsploraConfig{BaseURL: esplora.URL, MaxFeeRate: 50, RPS: 100, Retry: fastRetry})
		require.NoError(t, err)

		_, err = client.EstimateFeeRate(context.Background(), 2)
		require.ErrorIs(t, err, provider.ErrInvalidResponse)
	})
}

func TestSecretsAreRedacted(t *testing.T) {
	t.Parallel()

	const (
		key      = "SECRETKEY123"
		password = "hunter2"
		user     = "alice"
	)

	bitcoindCfg := provider.BitcoindConfig{
		URL: "https://node.example:8332/v2/" + key + "?token=" + key, User: user, Password: password,
	}
	esploraCfg := provider.EsploraConfig{BaseURL: "https://api.example/" + key + "/api"}

	bitcoindClient, err := provider.NewBitcoindClient(bitcoindCfg)
	require.NoError(t, err)

	esploraClient, err := provider.NewEsploraClient(esploraCfg)
	require.NoError(t, err)

	var slogOut bytes.Buffer

	logger := slog.New(slog.NewTextHandler(&slogOut, nil))
	logger.Info("config", "bitcoind", bitcoindCfg, "esplora", esploraCfg)

	marshalled := func(v any) string {
		raw, err := json.Marshal(v)
		require.NoError(t, err)

		return string(raw)
	}

	for name, out := range map[string]string{
		"bitcoind json":       marshalled(bitcoindCfg),
		"bitcoind json ptr":   marshalled(&bitcoindCfg),
		"esplora json":        marshalled(esploraCfg),
		"nested json":         marshalled(map[string]any{"cfg": bitcoindCfg, "list": []provider.EsploraConfig{esploraCfg}}),
		"slog":                slogOut.String(),
		"bitcoind client %+v": fmt.Sprintf("%+v", bitcoindClient),
		"bitcoind client %#v": fmt.Sprintf("%#v", bitcoindClient),
		"bitcoind client %v":  fmt.Sprintf("%v", bitcoindClient),
		"esplora client %+v":  fmt.Sprintf("%+v", esploraClient),
		"esplora client %#v":  fmt.Sprintf("%#v", esploraClient),
		"esplora config %+v":  fmt.Sprintf("%+v", esploraCfg),
		"bitcoind config %+v": fmt.Sprintf("%+v", bitcoindCfg),
		"bitcoind config %#v": fmt.Sprintf("%#v", bitcoindCfg),
		"bitcoind config ptr": fmt.Sprintf("%+v", &bitcoindCfg),
	} {
		require.NotContains(t, out, key, name)
		require.NotContains(t, out, password, name)
		require.NotContains(t, out, user+"\"", name)
		require.Contains(t, out, "example", name, "the host stays visible")
	}

	// Redaction is for output only: a config is still read as written.
	var read provider.BitcoindConfig

	require.NoError(t, json.Unmarshal([]byte(`{"url":"https://h/k","user":"u","password":"p","rps":3}`), &read))
	require.Equal(t, provider.BitcoindConfig{URL: "https://h/k", User: "u", Password: "p", RPS: 3}, read)
}

func TestInsecureHTTPIsRefused(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		cfg provider.BitcoindConfig
		ok  bool
	}{
		"remote http with basic auth":  {provider.BitcoindConfig{URL: "http://node.example:8332", User: "u", Password: "p"}, false},
		"remote http with userinfo":    {provider.BitcoindConfig{URL: "http://u:p@node.example:8332"}, false},
		"remote http with a key path":  {provider.BitcoindConfig{URL: "http://node.example/KEY"}, false},
		"remote http with a key query": {provider.BitcoindConfig{URL: "http://node.example/?apikey=KEY"}, false},
		"remote http with a cookie":    {provider.BitcoindConfig{URL: "http://node.example", CookieFile: "/x"}, false},
		"remote http opted in":         {provider.BitcoindConfig{URL: "http://node.example", User: "u", Password: "p", AllowInsecureHTTP: true}, true},
		"remote http without secrets":  {provider.BitcoindConfig{URL: "http://node.example:8332"}, true},
		"loopback ip":                  {provider.BitcoindConfig{URL: "http://127.0.0.1:8332", User: "u", Password: "p"}, true},
		"loopback ipv6":                {provider.BitcoindConfig{URL: "http://[::1]:8332", User: "u", Password: "p"}, true},
		"localhost":                    {provider.BitcoindConfig{URL: "http://localhost:8332/key", User: "u", Password: "p"}, true},
		"remote https":                 {provider.BitcoindConfig{URL: "https://node.example/KEY", User: "u", Password: "p"}, true},
	} {
		_, err := provider.NewBitcoindClient(tc.cfg)
		if tc.ok {
			require.NoError(t, err, name)
		} else {
			require.ErrorIs(t, err, provider.ErrInvalidConfig, name)
		}
	}

	for name, tc := range map[string]struct {
		cfg provider.EsploraConfig
		ok  bool
	}{
		"remote http with key path": {provider.EsploraConfig{BaseURL: "http://api.example/KEY/api"}, false},
		"opted in":                  {provider.EsploraConfig{BaseURL: "http://api.example/KEY/api", AllowInsecureHTTP: true}, true},
		"loopback":                  {provider.EsploraConfig{BaseURL: "http://127.0.0.1:3000/api"}, true},
		"https":                     {provider.EsploraConfig{BaseURL: "https://api.example/KEY/api"}, true},
	} {
		_, err := provider.NewEsploraClient(tc.cfg)
		if tc.ok {
			require.NoError(t, err, name)
		} else {
			require.ErrorIs(t, err, provider.ErrInvalidConfig, name)
		}
	}
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32

	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	t.Cleanup(target.Close)

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)

		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirector.Close)

	client, err := provider.NewBitcoindClient(provider.BitcoindConfig{
		URL: redirector.URL, User: "u", Password: "secret", Retry: fastRetry,
	})
	require.NoError(t, err)

	_, err = client.GetBestBlockHash(context.Background())

	var statusErr *provider.HTTPStatusError
	require.ErrorAs(t, err, &statusErr)
	require.Equal(t, http.StatusTemporaryRedirect, statusErr.StatusCode)
	require.Zero(t, hits.Load(), "the credentials were sent to the redirect target")

	esplora, err := provider.NewEsploraClient(provider.EsploraConfig{BaseURL: redirector.URL, RPS: 100, Retry: fastRetry})
	require.NoError(t, err)

	_, err = esplora.GetUtxos(context.Background(), "bc1q")
	require.ErrorAs(t, err, &statusErr)
	require.Equal(t, http.StatusTemporaryRedirect, statusErr.StatusCode)
	require.Zero(t, hits.Load())
}

func TestInsecureSkipVerifyIsLogged(t *testing.T) {
	t.Parallel()

	logs := &syncBuffer{}
	logger := hclog.New(&hclog.LoggerOptions{Output: logs, Level: hclog.Debug})

	_, err := provider.NewBitcoindClient(provider.BitcoindConfig{
		URL: "https://node.example/SECRETKEY123", TLS: provider.TLSConfig{InsecureSkipVerify: true}, Logger: logger,
	})
	require.NoError(t, err)
	require.Contains(t, logs.String(), "certificate verification is turned off")
	require.NotContains(t, logs.String(), "SECRETKEY123")
}

func TestResponseSizeCap(t *testing.T) {
	t.Parallel()

	const limit = 1000

	t.Run("bitcoind", func(t *testing.T) {
		t.Parallel()

		for name, tc := range map[string]struct {
			body string
			ok   bool
		}{
			"within the cap": {`{"result":"` + strings.Repeat("a", 64) + `","error":null}`, true},
			"one over":       {`{"result":"` + strings.Repeat("a", limit-len(`{"result":"","error":null}`)+1) + `","error":null}`, false},
			"far over":       {`{"result":"` + strings.Repeat("a", 10*limit) + `","error":null}`, false},
			"error body cap": {`{"result":null,"error":{"code":-1,"message":"` + strings.Repeat("a", 2*limit) + `"}}`, false},
		} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, tc.body)
			}))

			client, err := provider.NewBitcoindClient(provider.BitcoindConfig{URL: srv.URL, MaxResponseBytes: limit, Retry: fastRetry})
			require.NoError(t, err)

			var raw string

			_, err = client.GetBestBlockHash(context.Background())
			_ = raw

			if tc.ok {
				require.NotContains(t, fmt.Sprint(err), "larger than", name)
			} else {
				require.ErrorContains(t, err, "larger than", name)
			}

			srv.Close()
		}
	})

	t.Run("esplora", func(t *testing.T) {
		t.Parallel()

		for name, tc := range map[string]struct {
			size int
			ok   bool
		}{"at the cap": {limit, true}, "one over": {limit + 1, false}} {
			esplora := newMockEsplora(t, func(esploraReq, int) (int, string) {
				return http.StatusOK, "[" + strings.Repeat(" ", tc.size-2) + "]"
			})

			client, err := provider.NewEsploraClient(
				provider.EsploraConfig{BaseURL: esplora.URL, RPS: 100, MaxResponseBytes: limit, Retry: fastRetry})
			require.NoError(t, err)

			_, err = client.GetUtxos(context.Background(), "bc1q")
			if tc.ok {
				require.NoError(t, err, name)
			} else {
				require.ErrorContains(t, err, "larger than", name)
			}
		}
	})
}

func TestEsploraWaitsForTheRateLimiterAcrossAttempts(t *testing.T) {
	t.Parallel()

	esplora := newMockEsplora(t, func(esploraReq, int) (int, string) { return http.StatusOK, "[]" })

	// 2 requests/s: the second request must wait 500ms for the limiter, longer than the 200ms
	// an attempt has, so its first attempt fails inside the client. That failure is retried.
	client, err := provider.NewEsploraClient(provider.EsploraConfig{
		BaseURL: esplora.URL, RPS: 2,
		Retry: provider.RetryConfig{Timeout: 200 * time.Millisecond, RetryCount: 3, RetryWait: 400 * time.Millisecond},
	})
	require.NoError(t, err)

	_, err = client.GetUtxos(context.Background(), "bc1q")
	require.NoError(t, err)

	_, err = client.GetUtxos(context.Background(), "bc1q")
	require.NoError(t, err)
	require.Len(t, esplora.requests(), 2)

	var _ wire.MsgTx
}
