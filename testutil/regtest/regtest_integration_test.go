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

	var scan struct {
		Success     bool        `json:"success"`
		TotalAmount json.Number `json:"total_amount"`
	}

	node.Call(t, "scantxoutset", &scan, "start", []string{"addr(" + address + ")"})
	require.True(t, scan.Success)

	got, err := regtest.ParseBTC(scan.TotalAmount.String())
	require.NoError(t, err)
	require.Equal(t, int64(amount), got)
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
