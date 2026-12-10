package provider_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
)

// echoServer answers every request with status and a body that repeats the request path and
// query, as a proxy error page does, in raw and URL-encoded form.
func echoServer(t *testing.T, status int, extra string) *httptest.Server {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)

		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, "Cannot %s %s ?%s (%s) %s", r.Method, r.URL.Path, r.URL.RawQuery, r.URL.EscapedPath(), extra)
	}))
	t.Cleanup(srv.Close)

	return srv
}

// secretSuffixes are base URL tails that hold the key "SECRET KEY" in the path and in the query.
var secretSuffixes = map[string]string{
	"key in path":  "/v1/SECRET%20KEY/api",
	"key in query": "/api?key=SECRET%20KEY",
}

func requireNoSecret(t *testing.T, err error, logs string) {
	t.Helper()

	require.Error(t, err)

	for _, text := range []string{err.Error(), fmt.Sprintf("%+v", err), fmt.Sprintf("%#v", err), logs} {
		require.NotContains(t, text, "SECRET")
		require.NotContains(t, strings.ToLower(text), "secret%20key")
		require.NotContains(t, text, "KEY")
	}
}

func TestEsploraErrorBodyIsRedactedWhenURLHoldsKey(t *testing.T) {
	t.Parallel()

	for name, suffix := range secretSuffixes {
		for _, status := range []int{http.StatusNotFound, http.StatusBadRequest, http.StatusBadGateway} {
			t.Run(fmt.Sprintf("%s %d", name, status), func(t *testing.T) {
				t.Parallel()

				srv := echoServer(t, status, "")
				logs := &syncBuffer{}
				logger := hclog.New(&hclog.LoggerOptions{Output: logs, Level: hclog.Debug})

				client, err := provider.NewEsploraClient(provider.EsploraConfig{
					BaseURL: srv.URL + suffix, RPS: 1000, Retry: fastRetry, Logger: logger,
				})
				require.NoError(t, err)

				_, err = client.GetTx(context.Background(), chainhash.Hash{1})
				requireNoSecret(t, err, logs.String())

				var statusErr *provider.HTTPStatusError
				require.ErrorAs(t, err, &statusErr)
				require.Equal(t, status, statusErr.StatusCode)
				require.Empty(t, statusErr.Body)
			})
		}
	}
}

func TestEsploraRejectionStillMappedWhenBodyIsRedacted(t *testing.T) {
	t.Parallel()

	for name, suffix := range secretSuffixes {
		for body, want := range map[string]error{
			"txn-already-known":              provider.ErrAlreadyKnown,
			"bad-txns-inputs-missingorspent": provider.ErrMissingInputs,
		} {
			srv := echoServer(t, http.StatusBadRequest, body)

			client, err := provider.NewEsploraClient(provider.EsploraConfig{
				BaseURL: srv.URL + suffix, RPS: 1000, Retry: fastRetry,
			})
			require.NoError(t, err)

			_, err = client.Broadcast(context.Background(), sampleTx(t, 2, 1))
			require.ErrorIs(t, err, want, name)
			requireNoSecret(t, err, "")
		}
	}
}

func TestEsploraErrorBodyKeptWithoutKeyInURL(t *testing.T) {
	t.Parallel()

	srv := echoServer(t, http.StatusNotFound, "")

	client, err := provider.NewEsploraClient(provider.EsploraConfig{BaseURL: srv.URL, RPS: 1000, Retry: fastRetry})
	require.NoError(t, err)

	_, err = client.GetTx(context.Background(), chainhash.Hash{1})
	require.Error(t, err)
	require.Contains(t, err.Error(), "Cannot GET")
}

func TestBitcoindErrorBodyIsRedactedWhenURLHoldsKey(t *testing.T) {
	t.Parallel()

	for name, suffix := range map[string]string{
		"key in path":  "/v1/SECRET%20KEY",
		"key in query": "/?key=SECRET%20KEY",
	} {
		for _, status := range []int{http.StatusNotFound, http.StatusBadRequest, http.StatusBadGateway} {
			t.Run(fmt.Sprintf("%s %d", name, status), func(t *testing.T) {
				t.Parallel()

				srv := echoServer(t, status, "")
				logs := &syncBuffer{}
				logger := hclog.New(&hclog.LoggerOptions{Output: logs, Level: hclog.Debug})

				client, err := provider.NewBitcoindClient(provider.BitcoindConfig{
					Network: "regtest",
					URL:     srv.URL + suffix, Retry: fastRetry, Logger: logger,
				})
				require.NoError(t, err)

				_, err = client.GetBestBlockHash(context.Background())
				requireNoSecret(t, err, logs.String())

				var statusErr *provider.HTTPStatusError
				require.ErrorAs(t, err, &statusErr)
				require.Empty(t, statusErr.Body)
			})
		}
	}
}

// Rejection text in an error body is not mapped for bitcoind, redacted or not: only a JSON-RPC
// error with the request id carries the node's reason, so Broadcast does not take a proxy's page
// as "already known" (success) or "missing inputs".
func TestBitcoindRejectionInBodyIsNotMapped(t *testing.T) {
	t.Parallel()

	for _, body := range []string{"txn-already-known", "bad-txns-inputs-missingorspent"} {
		for _, path := range []string{"", "/v1/SECRET%20KEY"} {
			srv := echoServer(t, http.StatusBadRequest, body)

			client, err := provider.NewBitcoindClient(provider.BitcoindConfig{Network: "regtest", URL: srv.URL + path, Retry: fastRetry})
			require.NoError(t, err)

			txid, err := client.Broadcast(context.Background(), sampleTx(t, 2, 1))
			require.NotErrorIs(t, err, provider.ErrAlreadyKnown, body+path)
			require.NotErrorIs(t, err, provider.ErrMissingInputs, body+path)
			require.Zero(t, txid)

			var statusErr *provider.HTTPStatusError

			require.ErrorAs(t, err, &statusErr)
			require.Equal(t, http.StatusBadRequest, statusErr.StatusCode)
			requireNoSecret(t, err, "")
		}
	}
}

func TestBitcoindRPCErrorMessageIsRedactedWhenURLHoldsKey(t *testing.T) {
	t.Parallel()

	node := newMockNode(t, func(rpcCall, int) rpcReply {
		return rpcErr(-32601, "no route for /v1/SECRET KEY")
	})

	client, err := provider.NewBitcoindClient(provider.BitcoindConfig{Network: "regtest", URL: node.URL + "/v1/SECRET%20KEY", Retry: fastRetry})
	require.NoError(t, err)

	_, err = client.GetBestBlockHash(context.Background())
	require.ErrorIs(t, err, provider.ErrMethodNotFound) // still classified from the message/code
	requireNoSecret(t, err, "")

	// without a key in the URL the message is kept
	plain := newMockNode(t, func(rpcCall, int) rpcReply { return rpcErr(-8, "Block height out of range") })

	_, err = newTestBitcoind(t, plain.URL).GetBestBlockHash(context.Background())
	require.ErrorContains(t, err, "Block height out of range")
}

func TestBitcoindErrorBodyKeptWithoutKeyInURL(t *testing.T) {
	t.Parallel()

	srv := echoServer(t, http.StatusNotFound, "")

	_, err := newTestBitcoind(t, srv.URL).GetBestBlockHash(context.Background())
	require.ErrorContains(t, err, "Cannot POST")
}

// recorded request line of a captured call.
type seenRequest struct{ method, path, query string }

func TestEsploraRequestURLJoinsRouteOntoBase(t *testing.T) {
	t.Parallel()

	const (
		hash = "0000000000000000000000000000000000000000000000000000000000000001"
		addr = "bc1qexample"
	)

	for name, tc := range map[string]struct {
		suffix, wantPrefix, wantQuery string
	}{
		"path and query":      {"/api?key=K", "/api", "key=K"},
		"no path":             {"", "", ""},
		"no path with slash":  {"/", "", ""},
		"trailing slash":      {"/api/", "/api", ""},
		"trailing slash+key":  {"/api/?key=K", "/api", "key=K"},
		"escaped segment":     {"/a%2Fb/api", "/a%2Fb/api", ""},
		"escaped segment key": {"/a%20b/api?key=K", "/a%20b/api", "key=K"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var (
				mu   sync.Mutex
				seen []seenRequest
			)

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)

				mu.Lock()

				seen = append(seen, seenRequest{r.Method, r.URL.EscapedPath(), r.URL.RawQuery})
				mu.Unlock()

				switch {
				case strings.HasSuffix(r.URL.Path, "/blocks/tip/height"):
					_, _ = io.WriteString(w, "7")
				case strings.HasSuffix(r.URL.Path, "/blocks/tip/hash"):
					_, _ = io.WriteString(w, hash)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(srv.Close)

			client, err := provider.NewEsploraClient(provider.EsploraConfig{
				BaseURL: srv.URL + tc.suffix, RPS: 1000, Retry: fastRetry,
			})
			require.NoError(t, err)

			ctx := context.Background()
			tx := sampleTx(t, 2, 1)

			_, _ = client.GetUtxos(ctx, addr)
			_, _ = client.GetTip(ctx)
			_, _ = client.EstimateFeeRate(ctx, 6)
			_, _ = client.Broadcast(ctx, tx)
			_, _ = client.GetTx(ctx, tx.TxHash())
			_, _ = client.GetTxStatus(ctx, tx.TxHash())

			want := []seenRequest{
				{"GET", tc.wantPrefix + "/address/" + addr + "/utxo", tc.wantQuery},
				{"GET", tc.wantPrefix + "/blocks/tip/hash", tc.wantQuery},
				{"GET", tc.wantPrefix + "/blocks/tip/height", tc.wantQuery},
				{"GET", tc.wantPrefix + "/blocks/tip/hash", tc.wantQuery},
				{"GET", tc.wantPrefix + "/fee-estimates", tc.wantQuery},
				{"POST", tc.wantPrefix + "/tx", tc.wantQuery},
				{"GET", tc.wantPrefix + "/tx/" + tx.TxHash().String() + "/hex", tc.wantQuery},
				{"GET", tc.wantPrefix + "/tx/" + tx.TxHash().String() + "/status", tc.wantQuery},
			}

			mu.Lock()
			defer mu.Unlock()

			require.Equal(t, want, seen)
		})
	}
}

func TestTestMempoolAcceptMatchesResultsToTransactions(t *testing.T) {
	t.Parallel()

	first, second := sampleTx(t, 3, 1), sampleTx(t, 2, 2)

	entry := func(txid, wtxid string, allowed bool) map[string]any {
		m := map[string]any{"txid": txid, "allowed": allowed}
		if wtxid != "" {
			m["wtxid"] = wtxid
		}

		return m
	}

	firstE := entry(first.TxHash().String(), first.WitnessHash().String(), true)
	secondE := entry(second.TxHash().String(), second.WitnessHash().String(), false)

	run := func(t *testing.T, results ...any) ([]provider.MempoolAcceptResult, error) {
		t.Helper()

		node := newMockNode(t, func(rpcCall, int) rpcReply { return result(results) })

		return newTestBitcoind(t, node.URL).TestMempoolAccept(context.Background(), first, second)
	}

	t.Run("reordered results come back in submission order", func(t *testing.T) {
		t.Parallel()

		got, err := run(t, secondE, firstE)
		require.NoError(t, err)
		require.Equal(t, first.TxHash(), got[0].Txid)
		require.True(t, got[0].Allowed)
		require.Equal(t, second.TxHash(), got[1].Txid)
		require.False(t, got[1].Allowed)
	})

	t.Run("unknown txid", func(t *testing.T) {
		t.Parallel()

		_, err := run(t, firstE, entry(chainhash.Hash{9}.String(), "", true))
		require.ErrorIs(t, err, provider.ErrInvalidResponse)
	})

	t.Run("duplicate result", func(t *testing.T) {
		t.Parallel()

		_, err := run(t, firstE, firstE)
		require.ErrorIs(t, err, provider.ErrInvalidResponse)
	})

	t.Run("wtxid of another transaction", func(t *testing.T) {
		t.Parallel()

		_, err := run(t, firstE, entry(second.TxHash().String(), first.WitnessHash().String(), true))
		require.ErrorIs(t, err, provider.ErrInvalidResponse)
	})

	t.Run("unknown wtxid", func(t *testing.T) {
		t.Parallel()

		_, err := run(t, entry(first.TxHash().String(), chainhash.Hash{9}.String(), true), secondE)
		require.ErrorIs(t, err, provider.ErrInvalidResponse)
	})

	t.Run("missing result", func(t *testing.T) {
		t.Parallel()

		_, err := run(t, firstE)
		require.ErrorIs(t, err, provider.ErrInvalidResponse)
	})
}

// A long error body of multi-byte characters is read up to the excerpt limit; the excerpt does
// not end inside a character, for either client. Three paddings put the limit at every offset
// within a 3-byte character.
func TestErrorExcerptEndsOnACharacter(t *testing.T) {
	t.Parallel()

	clients := map[string]func(t *testing.T, url string) error{
		"bitcoind": func(t *testing.T, url string) error {
			t.Helper()

			_, err := newTestBitcoind(t, url).GetBestBlockHash(context.Background())

			return err
		},
		"esplora": func(t *testing.T, url string) error {
			t.Helper()

			client, err := provider.NewEsploraClient(provider.EsploraConfig{BaseURL: url, RPS: 1000, Retry: fastRetry})
			require.NoError(t, err)

			_, err = client.EstimateFeeRate(context.Background(), 6)

			return err
		},
	}

	for name, call := range clients {
		for pad := range 3 {
			t.Run(name+"/pad "+strconv.Itoa(pad), func(t *testing.T) {
				t.Parallel()

				srv := echoServer(t, http.StatusBadRequest, "proxy error"+strings.Repeat(" ", pad+1)+strings.Repeat("€", 400))

				var statusErr *provider.HTTPStatusError

				require.ErrorAs(t, call(t, srv.URL), &statusErr)
				require.Contains(t, statusErr.Body, "proxy error")
				require.True(t, utf8.ValidString(statusErr.Body), "excerpt ends inside a character")
			})
		}
	}
}
