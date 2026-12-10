package provider_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
)

const noIndexMessage = "No such mempool transaction. Use -txindex or provide a block hash to enable " +
	"blockchain transaction queries. Use gettransaction for wallet transactions."

// noIndexNode is a node without -txindex that does not have the transaction in its mempool.
func noIndexNode(t *testing.T) *mockNode {
	t.Helper()

	return newMockNode(t, func(call rpcCall, _ int) rpcReply {
		if call.Method == "getmempoolentry" {
			return rpcErr(-5, "Transaction not in mempool")
		}

		return rpcErr(-5, noIndexMessage)
	})
}

// Item 1: the txindex detection reads the raw message, so it survives the scrubbing.
func TestBitcoindTxIndexRequiredOnSecretURL(t *testing.T) {
	t.Parallel()

	txid := chainhash.Hash{7}

	for name, suffix := range map[string]string{"path": "/v1/KEY", "query": "/?key=K", "both": "/v1/KEY?key=K"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			client := newTestBitcoind(t, noIndexNode(t).URL+suffix)

			_, err := client.GetTx(context.Background(), txid)
			require.ErrorIs(t, err, provider.ErrTxIndexRequired)

			// a nil error here would be the "not found" status the node did not give
			_, err = client.GetTxStatus(context.Background(), txid)
			require.ErrorIs(t, err, provider.ErrTxIndexRequired)
		})
	}
}

// Item 7: only the fragments of the URL are scrubbed from an RPC message.
func TestBitcoindRPCMessageScrubsURLSecrets(t *testing.T) {
	t.Parallel()

	const (
		pathKey  = "SECRET KEY"
		queryKey = "Q V&1"
	)

	// the URL carries the path key and the query value in escaped form
	suffix := "/v1/SECRET%20KEY/api?key=Q%20V%261"

	echo := fmt.Sprintf("bad request to /v1/%s/api (%s, %s, %s, %s, %s, %s) min relay fee not met",
		pathKey, "SECRET%20KEY", "Q V&1", "Q+V%261", "Q%20V%261", "key=Q%20V%261", "api")

	node := newMockNode(t, func(rpcCall, int) rpcReply { return rpcErr(-26, echo+" txn-already-known") })

	client := newTestBitcoind(t, node.URL+suffix)

	_, err := client.Broadcast(context.Background(), sampleTx(t, 2, 1))
	require.ErrorIs(t, err, provider.ErrAlreadyKnown)

	for _, text := range []string{err.Error(), fmt.Sprintf("%+v", err)} {
		require.NotContains(t, text, "SECRET")
		require.NotContains(t, text, "Q V")
		require.NotContains(t, text, "Q+V")
		require.NotContains(t, text, "Q%20V")
		require.NotContains(t, text, "%261")
		require.Contains(t, text, "[redacted]")
		require.Contains(t, text, "min relay fee not met")
	}

	var rpcErr *provider.RPCError
	require.ErrorAs(t, err, &rpcErr)
	require.NotContains(t, rpcErr.Message, "SECRET")
}

func TestBitcoindRPCMessageScrubsUserinfo(t *testing.T) {
	t.Parallel()

	node := newMockNode(t, func(rpcCall, int) rpcReply { return rpcErr(-8, "login hunter2 for alice failed: bad block") })

	srv := strings.Replace(node.URL, "http://", "http://alice:hunter2@", 1)

	_, err := newTestBitcoind(t, srv).GetBestBlockHash(context.Background())
	require.Error(t, err)
	require.NotContains(t, err.Error(), "hunter2")
	require.NotContains(t, err.Error(), "alice")
	require.Contains(t, err.Error(), "bad block")
}

func TestBitcoindRPCMessageKeptOnPlainURL(t *testing.T) {
	t.Parallel()

	node := newMockNode(t, func(rpcCall, int) rpcReply { return rpcErr(-26, "min relay fee not met, 100 < 1000") })

	_, err := newTestBitcoind(t, node.URL).Broadcast(context.Background(), sampleTx(t, 2, 1))
	require.ErrorContains(t, err, "min relay fee not met, 100 < 1000")
}

func TestBitcoindRPCClassificationOnSecretURL(t *testing.T) {
	t.Parallel()

	for message, want := range map[string]error{
		"Transaction outputs already in utxo set /v1/KEY": provider.ErrAlreadyInChain,
		"txn-already-in-mempool /v1/KEY":                  provider.ErrAlreadyKnown,
		"bad-txns-inputs-missingorspent /v1/KEY":          provider.ErrMissingInputs,
	} {
		node := newMockNode(t, func(rpcCall, int) rpcReply { return rpcErr(-26, message) })

		_, err := newTestBitcoind(t, node.URL+"/v1/KEY").Broadcast(context.Background(), sampleTx(t, 2, 1))
		require.ErrorIs(t, err, want, message)
		require.NotContains(t, err.Error(), "KEY")
	}

	node := newMockNode(t, func(rpcCall, int) rpcReply { return rpcErr(-28, "Loading block index... /v1/KEY") })
	client, err := provider.NewBitcoindClient(provider.BitcoindConfig{
		Network: "regtest",
		URL:     node.URL + "/v1/KEY", Retry: provider.RetryConfig{Timeout: time.Second, RetryCount: 1, RetryWait: time.Millisecond},
	})
	require.NoError(t, err)

	_, err = client.GetBestBlockHash(context.Background())
	require.ErrorIs(t, err, provider.ErrNodeWarmingUp)
	require.NotContains(t, err.Error(), "KEY")
}

// Item 2: a 2xx body that does not parse is not quoted in the error.
func TestEsploraTipHeightErrorDoesNotQuoteBody(t *testing.T) {
	t.Parallel()

	const hash = "0000000000000000000000000000000000000000000000000000000000000001"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)

		if strings.HasSuffix(r.URL.Path, "/hash") {
			_, _ = io.WriteString(w, hash)

			return
		}

		_, _ = fmt.Fprintf(w, "Welcome %s", r.URL.Path)
	}))
	t.Cleanup(srv.Close)

	client, err := provider.NewEsploraClient(provider.EsploraConfig{BaseURL: srv.URL + "/v1/SECRETKEY/api", RPS: 1000, Retry: fastRetry})
	require.NoError(t, err)

	_, err = client.GetTip(context.Background())
	require.ErrorIs(t, err, provider.ErrInvalidResponse)
	require.NotContains(t, err.Error(), "SECRETKEY")
	require.NotContains(t, err.Error(), "Welcome")
}

func TestBitcoindParseErrorsDoNotQuoteValues(t *testing.T) {
	t.Parallel()

	node := newMockNode(t, func(call rpcCall, _ int) rpcReply {
		return result(map[string]any{"feerate": "SECRETKEY123"})
	})

	_, err := newTestBitcoind(t, node.URL).EstimateSmartFee(context.Background(), 6)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "SECRETKEY123")
}

// Item 3.
func TestTestMempoolAcceptDuplicateTransactions(t *testing.T) {
	t.Parallel()

	tx := sampleTx(t, 2, 1)

	node := newMockNode(t, func(rpcCall, int) rpcReply { return result([]any{}) })
	client := newTestBitcoind(t, node.URL)

	_, err := client.TestMempoolAccept(context.Background(), tx, tx)
	require.ErrorIs(t, err, provider.ErrInvalidArgument)
	require.NotErrorIs(t, err, provider.ErrInvalidResponse)

	// same txid, different witness
	malleated := tx.Copy()
	malleated.TxIn[0].Witness = wire.TxWitness{{9, 9}}
	require.Equal(t, tx.TxHash(), malleated.TxHash())
	require.NotEqual(t, tx.WitnessHash(), malleated.WitnessHash())

	_, err = client.TestMempoolAccept(context.Background(), tx, malleated)
	require.ErrorIs(t, err, provider.ErrInvalidArgument)

	require.Zero(t, node.count(""), "no RPC call for an invalid argument")
}

func TestTestMempoolAcceptTransactionWithoutWitness(t *testing.T) {
	t.Parallel()

	plain := wire.NewMsgTx(2)
	plain.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&chainhash.Hash{5}, 0), []byte{0x51}, nil))
	plain.AddTxOut(wire.NewTxOut(5_000, []byte{0x51}))
	require.Equal(t, plain.TxHash(), plain.WitnessHash())

	other := sampleTx(t, 2, 2)

	node := newMockNode(t, func(rpcCall, int) rpcReply {
		return result([]any{
			map[string]any{"txid": other.TxHash().String(), "wtxid": other.WitnessHash().String(), "allowed": false},
			map[string]any{"txid": plain.TxHash().String(), "wtxid": plain.WitnessHash().String(), "allowed": true},
		})
	})

	got, err := newTestBitcoind(t, node.URL).TestMempoolAccept(context.Background(), plain, other)
	require.NoError(t, err)
	require.Equal(t, plain.TxHash(), got[0].Txid)
	require.True(t, got[0].Allowed)
	require.Equal(t, other.TxHash(), got[1].Txid)
}

// Item 4.
func TestEsploraBaseURLEdges(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct{ suffix, wantPath, wantQuery string }{
		"query value ends with a slash": {"/api?key=K/", "/api/tx", "key=K/"},
		"escaped slash ends base path":  {"/api%2F", "/api%2F/tx", ""},
		"escaped slash, then slash":     {"/a%2Fb/", "/a%2Fb/tx", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var path, query string

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				path, query = r.URL.EscapedPath(), r.URL.RawQuery

				w.WriteHeader(http.StatusNotFound)
			}))
			t.Cleanup(srv.Close)

			client, err := provider.NewEsploraClient(provider.EsploraConfig{BaseURL: srv.URL + tc.suffix, RPS: 1000, Retry: fastRetry})
			require.NoError(t, err)

			_, _ = client.Broadcast(context.Background(), sampleTx(t, 2, 1))
			require.Equal(t, tc.wantPath, path)
			require.Equal(t, tc.wantQuery, query)
		})
	}
}

// byteReader returns a body one byte per Read.
type byteReader struct{ r *bytes.Reader }

func (b byteReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}

	return b.r.Read(p[:1])
}

func (byteReader) Close() error { return nil }

type fixedTransport func(*http.Request) (*http.Response, error)

func (f fixedTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Item 6: a short non-JSON error page read in tiny pieces is kept whole.
func TestBitcoindErrorExcerptIsCompleteForSlowBody(t *testing.T) {
	t.Parallel()

	page := "Cannot POST / - this is the long error page of a proxy that is not bitcoind, txn-already-known"
	require.Greater(t, len(page), 64)

	httpClient := &http.Client{Transport: fixedTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusBadRequest, Status: "400", Header: http.Header{}, Request: r,
			Body: byteReader{bytes.NewReader([]byte(page))},
		}, nil
	})}

	client, err := provider.NewBitcoindClient(provider.BitcoindConfig{
		Network: "regtest",
		URL:     "http://127.0.0.1:1", HTTPClient: httpClient, Retry: fastRetry,
	})
	require.NoError(t, err)

	_, err = client.Broadcast(context.Background(), sampleTx(t, 2, 1))
	require.ErrorContains(t, err, page)
	// the rejection text in a page without the request id is not mapped
	require.NotErrorIs(t, err, provider.ErrAlreadyKnown)

	var statusErr *provider.HTTPStatusError
	require.True(t, errors.As(err, &statusErr))
	require.Equal(t, page, statusErr.Body)
}

// A path segment with a '+' and a percent escape is scrubbed in its path-decoded form too.
func TestBitcoindRPCMessageScrubsPlusAndEscapedSegment(t *testing.T) {
	t.Parallel()

	node := newMockNode(t, func(rpcCall, int) rpcReply {
		return rpcErr(-26, "rejected a+b/c, also a b/c, min relay fee not met")
	})

	_, err := newTestBitcoind(t, node.URL+"/a+b%2Fc").Broadcast(context.Background(), sampleTx(t, 2, 1))
	require.Error(t, err)
	require.NotContains(t, err.Error(), "a+b/c")
	require.NotContains(t, err.Error(), "a b/c")
	require.Contains(t, err.Error(), "min relay fee not met")
}

// Classification reads the raw message, even when a URL segment occurs in the node's reason.
func TestBitcoindClassifiesBeforeScrubbing(t *testing.T) {
	t.Parallel()

	t.Run("txindex segment", func(t *testing.T) {
		t.Parallel()

		client := newTestBitcoind(t, noIndexNode(t).URL+"/txindex/KEY")

		_, err := client.GetTx(context.Background(), chainhash.Hash{7})
		require.ErrorIs(t, err, provider.ErrTxIndexRequired)
		require.NotContains(t, err.Error(), "KEY")
	})

	t.Run("mempool segment", func(t *testing.T) {
		t.Parallel()

		node := newMockNode(t, func(rpcCall, int) rpcReply { return rpcErr(-26, "txn-already-in-mempool") })

		_, err := newTestBitcoind(t, node.URL+"/mempool/KEY").Broadcast(context.Background(), sampleTx(t, 2, 1))
		require.ErrorIs(t, err, provider.ErrAlreadyKnown)
		require.NotContains(t, err.Error(), "KEY")
	})
}

// The type error of a decode names neither a value nor a field (map keys are response data).
func TestEsploraTypeErrorDoesNotQuoteKeys(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, `{"SECRETKEY": "x"}`)
	}))
	t.Cleanup(srv.Close)

	client, err := provider.NewEsploraClient(provider.EsploraConfig{BaseURL: srv.URL, RPS: 1000, Retry: fastRetry})
	require.NoError(t, err)

	_, err = client.EstimateFeeRate(context.Background(), 6)
	require.ErrorIs(t, err, provider.ErrInvalidResponse)
	require.NotContains(t, err.Error(), "SECRETKEY")
}

func TestBitcoindSubmitPackageTypeErrorDoesNotQuoteKeys(t *testing.T) {
	t.Parallel()

	node := newMockNode(t, func(rpcCall, int) rpcReply {
		return result(map[string]any{"package_msg": "success", "tx-results": map[string]any{"SECRETKEY": "x"}})
	})

	_, err := newTestBitcoind(t, node.URL).SubmitPackage(context.Background(), []*wire.MsgTx{sampleTx(t, 2, 1)})
	require.ErrorIs(t, err, provider.ErrInvalidResponse)
	require.NotContains(t, err.Error(), "SECRETKEY")
}

func TestBitcoindMalformedBitsIsNotQuoted(t *testing.T) {
	t.Parallel()

	hash, header := testHeader(t, 5, chainhash.Hash{1}, chainhash.Hash{2}, 1)
	header["bits"] = "SECRETVALUE"

	node := newMockNode(t, func(rpcCall, int) rpcReply { return result(header) })

	_, err := newTestBitcoind(t, node.URL).GetBlockHeader(context.Background(), hash)
	require.ErrorIs(t, err, provider.ErrInvalidResponse)
	require.NotContains(t, err.Error(), "SECRETVALUE")
}
