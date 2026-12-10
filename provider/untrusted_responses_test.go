package provider_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
)

// syncBuffer is a log sink that can be read while the logger writes.
func TestEsploraGetTxChecksTxid(t *testing.T) {
	t.Parallel()

	asked, other := sampleTx(t, 2, 4), sampleTx(t, 2, 5)
	esplora := newMockEsplora(t, func(esploraReq, int) (int, string) { return http.StatusOK, serialize(t, other) })

	got, err := newTestEsplora(t, esplora.URL).GetTx(context.Background(), asked.TxHash())
	require.ErrorIs(t, err, provider.ErrInvalidResponse)
	require.Nil(t, got)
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

		client, err := provider.NewBitcoindClient(provider.BitcoindConfig{Network: "regtest", URL: node.URL, MaxFeeRate: 50, Retry: fastRetry})
		require.NoError(t, err)

		_, err = client.EstimateFeeRate(context.Background(), 2)
		require.ErrorIs(t, err, provider.ErrInvalidResponse)

		client, err = provider.NewBitcoindClient(provider.BitcoindConfig{Network: "regtest", URL: node.URL, MaxFeeRate: 150, Retry: fastRetry})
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

			client, err := provider.NewBitcoindClient(provider.BitcoindConfig{Network: "regtest", URL: srv.URL, MaxResponseBytes: limit, Retry: fastRetry})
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

// A failed attempt must not leave fields behind for the next one: the first answer is a 503 that
// still carries a JSON result with a fee rate, the retry gets an answer without one.
func TestBitcoindRetryDoesNotKeepFieldsOfAFailedAttempt(t *testing.T) {
	t.Parallel()

	node := newMockNode(t, func(_ rpcCall, n int) rpcReply {
		if n == 1 {
			return rpcReply{
				Status: http.StatusServiceUnavailable,
				Result: map[string]any{"feerate": json.RawMessage("0.0001"), "blocks": 2},
			}
		}

		return result(map[string]any{"errors": []string{"Insufficient data or no feerate found"}, "blocks": 2})
	})

	_, err := newTestBitcoind(t, node.URL).EstimateFeeRate(context.Background(), 2)
	require.ErrorIs(t, err, provider.ErrNoFeeEstimate, "the fee rate of the failed attempt leaked into the retry")
	require.Equal(t, 2, node.count(""))
}

func TestEsploraRetryDoesNotKeepFieldsOfAFailedAttempt(t *testing.T) {
	t.Parallel()

	esplora := newMockEsplora(t, func(_ esploraReq, n int) (int, string) {
		if n == 1 {
			return http.StatusServiceUnavailable, `{"confirmed":true,"block_height":5,"block_hash":"` + strings.Repeat("0a", 32) + `"}`
		}

		return http.StatusOK, `{"confirmed":false}`
	})

	status, err := newTestEsplora(t, esplora.URL).GetTxStatus(context.Background(), hashOf(t, strings.Repeat("0b", 32)))
	require.NoError(t, err)
	require.Equal(t, provider.TxStatus{State: provider.TxStateMempool}, status)
}

// An error says what is wrong once: ErrInvalidResponse is wrapped once, not at every layer.
func TestInvalidResponseErrorsAreNotDoubled(t *testing.T) {
	t.Parallel()

	tx := sampleTx(t, 3, 1)

	errs := map[string]error{}

	badAmount := newMockNode(t, func(rpcCall, int) rpcReply {
		return result(map[string]any{"feerate": json.RawMessage("-1"), "blocks": 2})
	})
	_, errs["bad amount"] = newTestBitcoind(t, badAmount.URL).EstimateFeeRate(context.Background(), 2)

	aboveCap := newMockNode(t, func(rpcCall, int) rpcReply {
		return result(map[string]any{"feerate": json.RawMessage("21"), "blocks": 2})
	})
	_, errs["above cap"] = newTestBitcoind(t, aboveCap.URL).EstimateFeeRate(context.Background(), 2)

	effective := newMockNode(t, func(rpcCall, int) rpcReply {
		return result([]any{map[string]any{
			"txid": tx.TxHash().String(), "allowed": true,
			"fees": map[string]any{"base": json.RawMessage("0.00001"), "effective-feerate": json.RawMessage("5")},
		}})
	})
	_, errs["effective"] = newTestBitcoind(t, effective.URL).TestMempoolAccept(context.Background(), tx)

	esploraCap := newMockEsplora(t, func(esploraReq, int) (int, string) { return http.StatusOK, `{"2":99999}` })
	_, errs["esplora cap"] = newTestEsplora(t, esploraCap.URL).EstimateFeeRate(context.Background(), 2)

	for name, err := range errs {
		require.ErrorIs(t, err, provider.ErrInvalidResponse, name)
		require.Equal(t, 1, strings.Count(err.Error(), "invalid response"), "%s: %v", name, err)
		require.NotContains(t, err.Error(), "effective invalid", name)
	}
}
