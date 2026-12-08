//go:build integration

package regtest_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/testutil/regtest"
	"github.com/stretchr/testify/require"
)

// TestIntegrationMineAndFund is the regtest smoke test: it uses the CI node when
// BITCOIN_REGTEST_RPC_URL is set, otherwise a node of its own.
func TestIntegrationMineAndFund(t *testing.T) {
	t.Parallel()

	node := regtest.Start(t)

	start := node.BlockCount(t)
	hashes := node.Mine(t, 3)
	require.Len(t, hashes, 3)
	require.GreaterOrEqual(t, node.BlockCount(t), start+3)

	const amount = 12_345_678

	address := node.NewAddress(t)
	txid := node.Fund(t, address, amount)

	var tx struct {
		Confirmations int64 `json:"confirmations"`
	}

	node.WalletCall(t, "gettransaction", &tx, txid)
	require.GreaterOrEqual(t, tx.Confirmations, int64(1))

	var unspent []struct {
		Amount json.Number `json:"amount"`
	}

	// listunspent, not scantxoutset: only one scantxoutset may run per node at a time.
	node.WalletCall(t, "listunspent", &unspent, 1, 9_999_999, []string{address})
	require.Len(t, unspent, 1)

	got, err := regtest.ParseBTC(unspent[0].Amount.String())
	require.NoError(t, err)
	require.Equal(t, int64(amount), got)
}

// TestIntegrationManyNodesShareFunder funds 1 BTC for many Nodes on one bitcoind while the
// chain moves through several subsidy halvings, which per-test mining could not pay for.
func TestIntegrationManyNodesShareFunder(t *testing.T) {
	t.Parallel()

	first := regtest.Start(t)

	for range 20 {
		node := regtest.Attach(t, first.RPCURL, first.RPCUser, first.RPCPassword)
		node.Mine(t, 40)

		address := node.NewAddress(t)
		node.Fund(t, address, 100_000_000)

		var received json.Number

		node.WalletCall(t, "getreceivedbyaddress", &received, address, 1)

		got, err := regtest.ParseBTC(received.String())
		require.NoError(t, err)
		require.Equal(t, int64(100_000_000), got)
	}

	// 20 × 41 blocks put the chain past five regtest halvings (one every 150 blocks).
	require.Greater(t, first.BlockCount(t), int64(5*150))
}

// TestIntegrationLocalNodeLifecycle always launches its own bitcoind, so the start and stop
// path is covered even when the other tests attach to a shared node.
func TestIntegrationLocalNodeLifecycle(t *testing.T) {
	t.Parallel()

	node := regtest.StartLocal(t)
	require.NotEmpty(t, node.DataDir)

	node.Mine(t, 1)
	require.Equal(t, int64(1), node.BlockCount(t))

	require.NoError(t, node.Stop())
	require.NoError(t, node.Stop(), "Stop is idempotent")

	err := node.Client().Call(context.Background(), "getblockcount", nil)
	require.Error(t, err, "the RPC is gone after Stop")
}
