package provider_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
)

var fastRetry = provider.RetryConfig{Timeout: 2 * time.Second, RetryCount: 3, RetryWait: time.Millisecond}

type rpcCall struct {
	Method string
	Params []json.RawMessage
	Auth   string
}

// rpcReply is what a mock node answers: a result, or an error object (with the HTTP status
// bitcoind uses for it), or a bare HTTP status.
type rpcReply struct {
	Result  any
	Error   *provider.RPCError
	Status  int
	RawBody string
}

type mockNode struct {
	*httptest.Server

	mu    sync.Mutex
	calls []rpcCall
}

func (m *mockNode) recorded() []rpcCall {
	m.mu.Lock()
	defer m.mu.Unlock()

	return append([]rpcCall(nil), m.calls...)
}

func (m *mockNode) count(method string) int {
	n := 0

	for _, c := range m.recorded() {
		if method == "" || c.Method == method {
			n++
		}
	}

	return n
}

// newMockNode serves JSON-RPC; handle gets every call.
func newMockNode(t *testing.T, handle func(call rpcCall, n int) rpcReply) *mockNode {
	t.Helper()

	m := &mockNode{}
	m.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)

		var req struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}

		require.NoError(t, json.Unmarshal(body, &req))

		call := rpcCall{Method: req.Method, Params: req.Params, Auth: r.Header.Get("Authorization")}

		m.mu.Lock()
		m.calls = append(m.calls, call)
		n := len(m.calls)
		m.mu.Unlock()

		reply := handle(call, n)

		if reply.RawBody != "" {
			w.WriteHeader(reply.Status)
			_, _ = io.WriteString(w, reply.RawBody)

			return
		}

		resp := map[string]any{"id": req.ID, "result": reply.Result, "error": nil}
		status := http.StatusOK

		if reply.Error != nil {
			resp["result"] = nil
			resp["error"] = map[string]any{"code": reply.Error.Code, "message": reply.Error.Message}
			status = http.StatusInternalServerError
		}

		if reply.Status != 0 {
			status = reply.Status
		}

		w.WriteHeader(status)
		require.NoError(t, json.NewEncoder(w).Encode(resp))
	}))

	t.Cleanup(m.Close)

	return m
}

func rpcErr(code int, message string) rpcReply {
	return rpcReply{Error: &provider.RPCError{Code: code, Message: message}}
}

func result(v any) rpcReply {
	return rpcReply{Result: v}
}

// requestID reads the JSON-RPC request and returns its id as raw JSON, for a hand-written
// answer to echo. It runs in the server's goroutine, so a failure is reported with Errorf.
func requestID(t *testing.T, r *http.Request) string {
	t.Helper()

	var req struct {
		ID json.RawMessage `json:"id"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.ID) == 0 {
		t.Errorf("request has no readable id: %v", err)

		return "null"
	}

	return string(req.ID)
}

func newTestBitcoind(t *testing.T, url string) *provider.BitcoindClient {
	t.Helper()

	client, err := provider.NewBitcoindClient(provider.BitcoindConfig{Network: "regtest", URL: url, Retry: fastRetry})
	require.NoError(t, err)

	return client
}

func sampleTx(t *testing.T, version int32, seed byte) *wire.MsgTx {
	t.Helper()

	tx := wire.NewMsgTx(version)
	tx.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&chainhash.Hash{seed}, uint32(seed)), nil, [][]byte{{seed, 1, 2}}))
	tx.AddTxOut(wire.NewTxOut(10_000, []byte{0x51, 0x02, 0x4e, 0x73}))

	return tx
}

func serialize(t *testing.T, tx *wire.MsgTx) string {
	t.Helper()

	var sb strings.Builder

	hexWriter := hex.NewEncoder(&sb)
	require.NoError(t, tx.Serialize(hexWriter))

	return sb.String()
}

func hashOf(t *testing.T, s string) chainhash.Hash {
	t.Helper()

	h, err := chainhash.NewHashFromStr(s)
	require.NoError(t, err)

	return *h
}

func TestBitcoindConfigValidation(t *testing.T) {
	t.Parallel()

	cookie := filepath.Join(t.TempDir(), ".cookie")

	for name, tc := range map[string]struct {
		cfg provider.BitcoindConfig
		ok  bool
	}{
		"plain":            {provider.BitcoindConfig{Network: "regtest", URL: "http://127.0.0.1:8332"}, true},
		"basic auth":       {provider.BitcoindConfig{Network: "regtest", URL: "https://h", User: "u", Password: "p"}, true},
		"cookie":           {provider.BitcoindConfig{Network: "regtest", URL: "https://h", CookieFile: cookie}, true},
		"key in url":       {provider.BitcoindConfig{Network: "regtest", URL: "https://host.example/v1/key"}, true},
		"https with tls":   {provider.BitcoindConfig{Network: "regtest", URL: "https://h", TLS: provider.TLSConfig{InsecureSkipVerify: true}}, true},
		"empty url":        {provider.BitcoindConfig{}, false},
		"not a url":        {provider.BitcoindConfig{Network: "regtest", URL: "::"}, false},
		"wrong scheme":     {provider.BitcoindConfig{Network: "regtest", URL: "ftp://h"}, false},
		"no host":          {provider.BitcoindConfig{Network: "regtest", URL: "http://"}, false},
		"both auth":        {provider.BitcoindConfig{Network: "regtest", URL: "http://h", User: "u", Password: "p", CookieFile: cookie}, false},
		"password no user": {provider.BitcoindConfig{Network: "regtest", URL: "http://h", Password: "p"}, false},
		"tls on http":      {provider.BitcoindConfig{Network: "regtest", URL: "http://h", TLS: provider.TLSConfig{InsecureSkipVerify: true}}, false},
		"negative rps":     {provider.BitcoindConfig{Network: "regtest", URL: "http://h", RPS: -1}, false},
		"missing ca file":  {provider.BitcoindConfig{Network: "regtest", URL: "https://h", TLS: provider.TLSConfig{CAFile: "/nonexistent.pem"}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := provider.NewBitcoindClient(tc.cfg)
			if tc.ok {
				require.NoError(t, err)

				return
			}

			require.ErrorIs(t, err, provider.ErrInvalidConfig)
		})
	}
}

func TestBitcoindConfigStringHidesSecrets(t *testing.T) {
	t.Parallel()

	cfg := provider.BitcoindConfig{Network: "regtest", URL: "https://node.example/secret-api-key", User: "alice", Password: "hunter2"}

	for _, s := range []string{cfg.String(), fmt.Sprintf("%v", cfg), fmt.Sprintf("%+v", cfg), fmt.Sprintf("%#v", cfg)} {
		require.NotContains(t, s, "hunter2")
		require.NotContains(t, s, "alice")
		require.NotContains(t, s, "secret-api-key")
		require.Contains(t, s, "node.example")
	}

	esplora := provider.EsploraConfig{BaseURL: "https://api.example/secret-api-key/api"}
	require.NotContains(t, fmt.Sprintf("%+v %#v", esplora, esplora), "secret-api-key")
}

func TestBitcoindAuthHeader(t *testing.T) {
	t.Parallel()

	node := newMockNode(t, func(rpcCall, int) rpcReply { return result("00" + strings.Repeat("11", 31)) })

	t.Run("user and password", func(t *testing.T) {
		t.Parallel()

		client, err := provider.NewBitcoindClient(
			provider.BitcoindConfig{Network: "regtest", URL: node.URL, User: "alice", Password: "s3cret", Retry: fastRetry})
		require.NoError(t, err)

		_, err = client.GetBestBlockHash(context.Background())
		require.NoError(t, err)

		calls := node.recorded()
		require.Equal(t, "Basic YWxpY2U6czNjcmV0", calls[len(calls)-1].Auth) // alice:s3cret
	})

	t.Run("cookie file is read per request", func(t *testing.T) {
		t.Parallel()

		node := newMockNode(t, func(rpcCall, int) rpcReply { return result("00" + strings.Repeat("11", 31)) })
		cookie := filepath.Join(t.TempDir(), ".cookie")
		require.NoError(t, os.WriteFile(cookie, []byte("__cookie__:first\n"), 0o600))

		client, err := provider.NewBitcoindClient(provider.BitcoindConfig{Network: "regtest", URL: node.URL, CookieFile: cookie, Retry: fastRetry})
		require.NoError(t, err)

		_, err = client.GetBestBlockHash(context.Background())
		require.NoError(t, err)

		require.NoError(t, os.WriteFile(cookie, []byte("__cookie__:second\n"), 0o600)) // the node restarted

		_, err = client.GetBestBlockHash(context.Background())
		require.NoError(t, err)

		calls := node.recorded()
		require.Len(t, calls, 2)
		require.Equal(t, "Basic X19jb29raWVfXzpmaXJzdA==", calls[0].Auth)
		require.Equal(t, "Basic X19jb29raWVfXzpzZWNvbmQ=", calls[1].Auth)
	})

	t.Run("none", func(t *testing.T) {
		t.Parallel()

		node := newMockNode(t, func(rpcCall, int) rpcReply { return result("00" + strings.Repeat("11", 31)) })

		_, err := newTestBitcoind(t, node.URL).GetBestBlockHash(context.Background())
		require.NoError(t, err)
		require.Empty(t, node.recorded()[0].Auth)
	})

	t.Run("bad cookie file", func(t *testing.T) {
		t.Parallel()

		client, err := provider.NewBitcoindClient(provider.BitcoindConfig{
			Network: "regtest",
			URL:     node.URL, CookieFile: filepath.Join(t.TempDir(), "missing"), Retry: fastRetry,
		})
		require.NoError(t, err)

		_, err = client.GetBestBlockHash(context.Background())
		require.Error(t, err)
	})
}

func TestBitcoindBroadcastErrorMapping(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		code    int
		message string
		want    error
	}{
		"already in block chain": {-27, "Transaction already in block chain", provider.ErrAlreadyInChain},
		"outputs in utxo set":    {-27, "Transaction outputs already in utxo set", provider.ErrAlreadyInChain},
		"utxo set by message":    {-26, "Transaction outputs already in utxo set", provider.ErrAlreadyInChain},
		"txn-already-known":      {-26, "txn-already-known", provider.ErrAlreadyKnown},
		"txn-already-in-mempool": {-26, "txn-already-in-mempool", provider.ErrAlreadyKnown},
		"missing or spent":       {-25, "bad-txns-inputs-missingorspent", provider.ErrMissingInputs},
		"old missing inputs":     {-25, "Missing inputs", provider.ErrMissingInputs},
		"method not found":       {-32601, "Method not found", provider.ErrMethodNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			node := newMockNode(t, func(rpcCall, int) rpcReply { return rpcErr(tc.code, tc.message) })

			_, err := newTestBitcoind(t, node.URL).Broadcast(context.Background(), sampleTx(t, 2, 1))
			require.ErrorIs(t, err, tc.want)

			var rpcError *provider.RPCError
			require.ErrorAs(t, err, &rpcError)
			require.Equal(t, tc.code, rpcError.Code)
			require.Contains(t, err.Error(), tc.message)

			// A rejection is an answer: it is not retried.
			require.Equal(t, 1, node.count("sendrawtransaction"))
		})
	}

	t.Run("other rejections stay untyped and are not retried", func(t *testing.T) {
		t.Parallel()

		node := newMockNode(t, func(rpcCall, int) rpcReply { return rpcErr(-26, "min relay fee not met") })

		_, err := newTestBitcoind(t, node.URL).Broadcast(context.Background(), sampleTx(t, 2, 1))
		require.Error(t, err)
		require.NotErrorIs(t, err, provider.ErrAlreadyKnown)
		require.NotErrorIs(t, err, provider.ErrAlreadyInChain)
		require.NotErrorIs(t, err, provider.ErrMissingInputs)
		require.Equal(t, 1, node.count(""))
	})
}

func TestBitcoindBroadcast(t *testing.T) {
	t.Parallel()

	tx := sampleTx(t, 3, 7)
	node := newMockNode(t, func(rpcCall, int) rpcReply { return result(tx.TxHash().String()) })

	txid, err := newTestBitcoind(t, node.URL).Broadcast(context.Background(), tx)
	require.NoError(t, err)
	require.Equal(t, tx.TxHash(), txid)

	calls := node.recorded()
	require.Len(t, calls, 1)
	require.Equal(t, "sendrawtransaction", calls[0].Method)
	require.JSONEq(t, `"`+serialize(t, tx)+`"`, string(calls[0].Params[0]))
}

func TestBitcoindFeeRateConversion(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		btcPerKvB string
		satPerVB  float64
		satPerKvB int64
	}{
		"1 sat/vB":        {"0.00001000", 1, 1000},
		"fractional":      {"0.00012345", 12.345, 12345},
		"min relay":       {"0.00000100", 0.1, 100},
		"exponent":        {"1e-05", 1, 1000},
		"large":           {"0.05", 5_000, 5_000_000},
		"no float errors": {"0.00001001", 1.001, 1001},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			node := newMockNode(t, func(call rpcCall, _ int) rpcReply {
				require.Equal(t, "estimatesmartfee", call.Method)
				require.JSONEq(t, "6", string(call.Params[0]))

				// json.RawMessage keeps the number exactly as bitcoind prints it.
				return result(map[string]any{"feerate": json.RawMessage(tc.btcPerKvB), "blocks": 6})
			})
			client := newTestBitcoind(t, node.URL)

			rate, err := client.EstimateFeeRate(context.Background(), 6)
			require.NoError(t, err)
			require.InDelta(t, tc.satPerVB, float64(rate), 1e-9)
			require.Equal(t, tc.satPerKvB, rate.SatPerKvB())

			estimate, err := client.EstimateSmartFee(context.Background(), 6)
			require.NoError(t, err)
			require.EqualValues(t, 6, estimate.Blocks)
		})
	}
}

func TestBitcoindEstimateFeeNoEstimate(t *testing.T) {
	t.Parallel()

	node := newMockNode(t, func(rpcCall, int) rpcReply {
		return result(map[string]any{"errors": []string{"Insufficient data or no feerate found"}, "blocks": 2})
	})
	client := newTestBitcoind(t, node.URL)

	_, err := client.EstimateFeeRate(context.Background(), 2)
	require.ErrorIs(t, err, provider.ErrNoFeeEstimate)
	require.Contains(t, err.Error(), "Insufficient data")
	require.Equal(t, 1, node.count(""))
}

func TestBitcoindRetries(t *testing.T) {
	t.Parallel()

	bestHash := strings.Repeat("ab", 32)

	t.Run("transient HTTP errors then success", func(t *testing.T) {
		t.Parallel()

		node := newMockNode(t, func(_ rpcCall, n int) rpcReply {
			if n < 3 {
				return rpcReply{Status: http.StatusServiceUnavailable, RawBody: "busy"}
			}

			return result(bestHash)
		})

		hash, err := newTestBitcoind(t, node.URL).GetBestBlockHash(context.Background())
		require.NoError(t, err)
		require.Equal(t, hashOf(t, bestHash), hash)
		require.Equal(t, 3, node.count(""))
	})

	t.Run("warm-up and a busy scan are retried", func(t *testing.T) {
		t.Parallel()

		node := newMockNode(t, func(_ rpcCall, n int) rpcReply {
			switch n {
			case 1:
				return rpcErr(-28, "Loading block index...")
			case 2:
				return rpcErr(-8, "Scan already in progress, use action \"abort\" or \"status\"")
			default:
				return result(map[string]any{"success": true, "unspents": []any{}})
			}
		})

		utxos, err := newTestBitcoind(t, node.URL).GetUtxos(context.Background(), "bc1qexample")
		require.NoError(t, err)
		require.Empty(t, utxos)
		require.Equal(t, 3, node.count(""))
	})

	t.Run("attempts used up", func(t *testing.T) {
		t.Parallel()

		node := newMockNode(t, func(rpcCall, int) rpcReply { return rpcReply{Status: http.StatusBadGateway, RawBody: "bad gateway"} })

		_, err := newTestBitcoind(t, node.URL).GetBestBlockHash(context.Background())
		require.ErrorIs(t, err, common.ErrRetryTimeout)

		var statusErr *provider.HTTPStatusError
		require.ErrorAs(t, err, &statusErr)
		require.Equal(t, http.StatusBadGateway, statusErr.StatusCode)
		require.Equal(t, 3, node.count(""))
	})

	t.Run("retry count of one means a single attempt", func(t *testing.T) {
		t.Parallel()

		node := newMockNode(t, func(rpcCall, int) rpcReply { return rpcReply{Status: http.StatusBadGateway, RawBody: "x"} })
		client, err := provider.NewBitcoindClient(provider.BitcoindConfig{
			Network: "regtest",
			URL:     node.URL, Retry: provider.RetryConfig{RetryCount: 1, RetryWait: time.Millisecond},
		})
		require.NoError(t, err)

		_, err = client.GetBestBlockHash(context.Background())
		require.Error(t, err)
		require.Equal(t, 1, node.count(""))
	})

	t.Run("not retried", func(t *testing.T) {
		t.Parallel()

		for name, reply := range map[string]rpcReply{
			"unauthorized":   {Status: http.StatusUnauthorized, RawBody: ""},
			"forbidden":      {Status: http.StatusForbidden, RawBody: "forbidden"},
			"bad request":    {Status: http.StatusBadRequest, RawBody: "bad"},
			"rpc error":      rpcErr(-8, "invalid parameter"),
			"malformed json": {Status: http.StatusOK, RawBody: "{not json"},
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()

				node := newMockNode(t, func(rpcCall, int) rpcReply { return reply })

				_, err := newTestBitcoind(t, node.URL).GetBestBlockHash(context.Background())
				require.Error(t, err)
				require.NotErrorIs(t, err, common.ErrRetryTimeout)
				require.Equal(t, 1, node.count(""))
			})
		}
	})

	t.Run("connection refused is retried", func(t *testing.T) {
		t.Parallel()

		node := newMockNode(t, func(rpcCall, int) rpcReply { return result(bestHash) })
		url := node.URL

		node.Close()

		_, err := newTestBitcoind(t, url).GetBestBlockHash(context.Background())
		require.ErrorIs(t, err, common.ErrRetryTimeout)
	})
}

func TestBitcoindContext(t *testing.T) {
	t.Parallel()

	t.Run("cancel while waiting for the answer", func(t *testing.T) {
		t.Parallel()

		var calls atomic.Int32

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body) // the server notices a closed connection only after the body is read

			calls.Add(1)
			cancel() // the cancellation happens while the request is in flight

			<-r.Context().Done()
		}))
		t.Cleanup(srv.Close)

		_, err := newTestBitcoind(t, srv.URL).GetBestBlockHash(ctx)

		require.ErrorIs(t, err, context.Canceled)
		require.NotErrorIs(t, err, common.ErrRetryTimeout)
		require.EqualValues(t, 1, calls.Load(), "a cancelled call is not retried")
	})

	t.Run("context already done", func(t *testing.T) {
		t.Parallel()

		node := newMockNode(t, func(rpcCall, int) rpcReply { return result("x") })

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err := newTestBitcoind(t, node.URL).GetBestBlockHash(ctx)
		require.ErrorIs(t, err, context.Canceled)
		require.Zero(t, node.count(""))
	})

	t.Run("caller deadline ends the call", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)

			<-r.Context().Done()
		}))
		t.Cleanup(srv.Close)

		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()

		_, err := newTestBitcoind(t, srv.URL).GetBestBlockHash(ctx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NotErrorIs(t, err, common.ErrRetryTimeout)
	})

	t.Run("attempt timeout is retried", func(t *testing.T) {
		t.Parallel()

		var calls atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id := requestID(t, r)

			if calls.Add(1) == 1 {
				<-r.Context().Done()

				return
			}

			_, _ = io.WriteString(w, `{"id":`+id+`,"result":"`+strings.Repeat("cd", 32)+`","error":null}`)
		}))
		t.Cleanup(srv.Close)

		client, err := provider.NewBitcoindClient(provider.BitcoindConfig{
			Network: "regtest",
			URL:     srv.URL, Retry: provider.RetryConfig{Timeout: 100 * time.Millisecond, RetryCount: 3, RetryWait: time.Millisecond},
		})
		require.NoError(t, err)

		hash, err := client.GetBestBlockHash(context.Background())
		require.NoError(t, err)
		require.Equal(t, hashOf(t, strings.Repeat("cd", 32)), hash)
		require.EqualValues(t, 2, calls.Load())
	})
}

func TestBitcoindTLS(t *testing.T) {
	t.Parallel()

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"id":`+requestID(t, r)+`,"result":"`+strings.Repeat("ef", 32)+`","error":null}`)
	}))
	t.Cleanup(srv.Close)

	caFile := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(caFile,
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600))

	get := func(t *testing.T, cfg provider.BitcoindConfig) error {
		t.Helper()

		cfg.URL = srv.URL
		cfg.Retry = fastRetry

		client, err := provider.NewBitcoindClient(cfg)
		require.NoError(t, err)

		_, err = client.GetBestBlockHash(context.Background())

		return err
	}

	t.Run("unknown certificate is refused by default", func(t *testing.T) {
		t.Parallel()

		err := get(t, provider.BitcoindConfig{Network: "regtest"})
		require.Error(t, err)
		require.NotContains(t, err.Error(), srv.URL)
	})

	t.Run("CA file", func(t *testing.T) {
		t.Parallel()

		require.NoError(t, get(t, provider.BitcoindConfig{Network: "regtest", TLS: provider.TLSConfig{CAFile: caFile}}))
	})

	t.Run("insecure skip verify", func(t *testing.T) {
		t.Parallel()

		require.NoError(t, get(t, provider.BitcoindConfig{Network: "regtest", TLS: provider.TLSConfig{InsecureSkipVerify: true}}))
	})

	t.Run("CA file without a certificate", func(t *testing.T) {
		t.Parallel()

		empty := filepath.Join(t.TempDir(), "empty.pem")
		require.NoError(t, os.WriteFile(empty, []byte("not pem"), 0o600))

		_, err := provider.NewBitcoindClient(provider.BitcoindConfig{Network: "regtest", URL: srv.URL, TLS: provider.TLSConfig{CAFile: empty}})
		require.ErrorIs(t, err, provider.ErrInvalidConfig)
	})
}

func TestBitcoindErrorsDoNotLeakURL(t *testing.T) {
	t.Parallel()

	node := newMockNode(t, func(rpcCall, int) rpcReply { return result("x") })
	url := node.URL + "/v2/very-secret-key"

	node.Close()

	_, err := newTestBitcoind(t, url).GetBestBlockHash(context.Background())
	require.Error(t, err)
	require.NotContains(t, err.Error(), "very-secret-key")
}

func TestBitcoindRateLimit(t *testing.T) {
	t.Parallel()

	node := newMockNode(t, func(rpcCall, int) rpcReply { return result(strings.Repeat("ab", 32)) })

	client, err := provider.NewBitcoindClient(provider.BitcoindConfig{Network: "regtest", URL: node.URL, RPS: 10, Retry: fastRetry})
	require.NoError(t, err)

	start := time.Now().UTC()

	for range 4 {
		_, err = client.GetBestBlockHash(context.Background())
		require.NoError(t, err)
	}

	// 4 requests at 10/s with a burst of 1 take at least 3 intervals.
	require.GreaterOrEqual(t, time.Since(start), 250*time.Millisecond)
}
