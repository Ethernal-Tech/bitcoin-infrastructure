package provider_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
)

// syncBuffer is a log sink that can be read while the logger writes.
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
