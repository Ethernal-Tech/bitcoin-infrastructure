//go:build integration

package indexer_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/testutil/regtest"
)

// blockStats is what getblockstats says about a block.
type blockStats struct {
	FeeratePercentiles []int64 `json:"feerate_percentiles"`
	TotalWeight        int64   `json:"total_weight"`
	Txs                int64   `json:"txs"`
}

func getBlockStats(t *testing.T, node *regtest.Node, height int64) blockStats {
	t.Helper()

	var hash string

	node.Call(t, "getblockhash", &hash, height)

	var stats blockStats

	node.Call(t, "getblockstats", &stats, hash, []string{"feerate_percentiles", "total_weight", "txs"})
	require.Len(t, stats.FeeratePercentiles, indexer.NumFeePercentiles)

	return stats
}

// primeFunder gives the test wallet (the one WalletCall uses) 10 BTC in a confirmed coin. The
// scenarios send many transactions into one block; they spend each other's change (minconf 0).
func primeFunder(t *testing.T, node *regtest.Node) {
	t.Helper()

	node.Fund(t, node.NewAddress(t), 1_000_000_000)
}

// sendAtRate pays outputs new addresses from the funder wallet at rate sat/vB. More outputs make
// the transaction heavier, so a block gets transactions of different weights.
func sendAtRate(t *testing.T, node *regtest.Node, rate float64, outputs int) string {
	t.Helper()

	amounts := make(map[string]json.Number, outputs)
	for range outputs {
		amounts[node.NewAddress(t)] = json.Number(regtest.FormatBTC(50_000))
	}

	var txid string

	// sendmany(dummy, amounts, minconf, comment, subtractfeefrom, replaceable, conf_target,
	// estimate_mode, fee_rate)
	node.WalletCall(t, "sendmany", &txid, "", amounts, 0, "", []string{}, true, nil, "unset", rate)

	return txid
}

// requireStatsMatchNode checks the statistics of the block at height against getblockstats: the
// transaction count, the weight and every percentile, as sat/vB rounded down.
func requireStatsMatchNode(t *testing.T, node *regtest.Node, db indexer.FeeStatsStorage, height int64) {
	t.Helper()

	want := getBlockStats(t, node, height)

	got, err := db.GetFeeStats(height)
	require.NoError(t, err, "height %d", height)

	var nodeHash string

	node.Call(t, "getblockhash", &nodeHash, height)
	require.Equal(t, hashOf(t, nodeHash), got.Hash)

	require.Equal(t, want.Txs-1, int64(got.TxCount), "height %d: transactions without the coinbase", height)
	require.Equal(t, want.TotalWeight, got.TotalWeight, "height %d", height)

	for i, p := range indexer.FeePercentilePoints() {
		require.Equal(t, want.FeeratePercentiles[i], got.FeeRatePercentiles[i].SatPerVByte(),
			"height %d: percentile %d in sat/vB", height, p)
	}
}

// feeScenario mines blocks with transactions at distinct fee rates and weights and returns the
// heights of the blocks that have any.
func feeScenario(t *testing.T, node *regtest.Node) []int64 {
	t.Helper()

	blocks := [][]struct {
		rate    float64
		outputs int
	}{
		{{2, 1}, {3, 1}, {5, 4}, {8, 1}, {13, 2}, {21, 1}, {34, 6}, {55, 1}},
		{{1, 3}, {1, 1}, {1.5, 1}, {250, 1}},
		{{10, 1}},
		{{7.5, 2}, {7.5, 1}, {7.5, 5}, {12.25, 1}, {3.5, 3}},
	}

	heights := make([]int64, 0, len(blocks))

	for _, block := range blocks {
		for _, tx := range block {
			sendAtRate(t, node, tx.rate, tx.outputs)
		}

		node.Mine(t, 1)

		heights = append(heights, node.BlockCount(t))
	}

	return heights
}

// The percentiles equal getblockstats' feerate_percentiles, for a head block and for the same
// block once it is confirmed, and for blocks without transactions. The unit is sat/kvB here and
// sat/vB there: the stored value divided by 1000, rounded down, is what Core reports.
func TestIntegrationFeeStatsMatchGetBlockStats(t *testing.T) {
	t.Parallel()

	node := privateNode(t)
	primeFunder(t, node)

	cfg := integrationConfig(node.BlockCount(t)+1, node.NewAddress(t))
	h := start(t, newClient(t, node), cfg, dbPath(t))

	heights := feeScenario(t, node)

	// Two empty blocks on top: the scenario blocks above the confirmed height are in the head view
	// until confirmations-1 blocks are mined on top.
	node.Mine(t, 2)
	waitFeeTip(t, h.db, node.BlockCount(t))

	point, err := h.db.GetLatestConfirmedPoint()
	require.NoError(t, err)

	head := 0

	for _, height := range heights {
		if height > point.Height {
			head++
		}

		requireStatsMatchNode(t, node, h.db, height)
	}

	require.Positive(t, head, "some of the blocks were checked as head blocks")

	// An empty block: zeros as in getblockstats.
	empty := node.BlockCount(t)
	requireStatsMatchNode(t, node, h.db, empty)

	stats, err := h.db.GetFeeStats(empty)
	require.NoError(t, err)
	require.Zero(t, stats.TxCount)
	require.Equal(t, [indexer.NumFeePercentiles]indexer.FeeRateSatPerKvB{}, stats.FeeRatePercentiles)

	// Confirm everything: the same blocks, now from the confirmed view.
	node.Mine(t, confirmations)
	waitConfirmed(t, h.db, node.BlockCount(t)-confirmations+1)

	for _, height := range heights {
		requireStatsMatchNode(t, node, h.db, height)
	}

	// The scenario has distinct rates, so the percentiles do spread out and the check above is not
	// a comparison of equal values.
	first := getBlockStats(t, node, heights[0])
	require.Less(t, first.FeeratePercentiles[0], first.FeeratePercentiles[indexer.NumFeePercentiles-1])
}

// Indexers that start at different heights (and with different confirmation depths, so the
// reference block is a confirmed block for one and a head block for another) agree on the
// reference block and the base rate, and so does one that restarts.
func TestIntegrationBaseRateAgreesAcrossStartHeightsAndRestarts(t *testing.T) {
	t.Parallel()

	node := privateNode(t)
	primeFunder(t, node)

	addr := node.NewAddress(t)
	first := node.BlockCount(t) + 1

	// Blocks with transactions until the tip is in the middle of a rounding window (tip % 6 == 3 gives
	// H_fee = tip - 4), at least 12 blocks.
	for i := 0; ; i++ {
		sendAtRate(t, node, float64(2+(i*7)%40), 1+i%3)
		sendAtRate(t, node, float64(3+(i*11)%50)+0.5, 1)
		node.Mine(t, 1)

		if i >= 11 && node.BlockCount(t)%6 == 3 {
			break
		}
	}

	tip := node.BlockCount(t)
	feeHeight := tip - 4

	type run struct {
		name  string
		start int64
		depth uint
	}

	runs := []run{
		{"from the first block, depth 6", first, 6},
		{"from 7 blocks later, depth 6", first + 7, 6},
		{"from 5 blocks below H_fee, depth 6", feeHeight - 5, 6},
		{"from the first block, depth 2", first, 2},
		{"from H_fee, depth 3", feeHeight, 3},
	}

	refs := make([]*indexer.FeeReference, 0, len(runs))

	for _, r := range runs {
		cfg := integrationConfig(r.start, addr)
		cfg.ConfirmationBlockCount = r.depth

		h := start(t, newClient(t, node), cfg, dbPath(t))
		waitFeeTip(t, h.db, tip)

		src, err := indexer.NewFeeRateSource(h.db, newClient(t, node), indexer.FeeRateConfig{MaxFeeRate: maxRate})
		require.NoError(t, err)

		ref, err := src.Reference(t.Context())
		require.NoError(t, err, r.name)

		refs = append(refs, ref)

		// Restart on the same database: the same reference.
		path := dbPath(t)
		h2 := start(t, newClient(t, node), cfg, path)
		waitFeeTip(t, h2.db, tip)
		h2.stop()

		h2 = start(t, newClient(t, node), cfg, path)
		waitFeeTip(t, h2.db, tip)

		src2, err := indexer.NewFeeRateSource(h2.db, newClient(t, node), indexer.FeeRateConfig{MaxFeeRate: maxRate})
		require.NoError(t, err)

		again, err := src2.Reference(t.Context())
		require.NoError(t, err, r.name)
		require.Equal(t, ref, again, "%s: after a restart", r.name)
	}

	var nodeHash string

	node.Call(t, "getblockhash", &nodeHash, feeHeight)

	stats := getBlockStats(t, node, feeHeight)
	require.Positive(t, stats.FeeratePercentiles[indexer.FeePercentileP75Index], "H_fee holds transactions")

	for i, ref := range refs {
		// H_fee is a confirmed block when the depth is small enough, a head block otherwise.
		require.Equal(t, feeHeight <= tip-int64(runs[i].depth)+1, ref.Confirmed, runs[i].name)

		ref.Confirmed = refs[0].Confirmed
		require.Equal(t, refs[0], ref, runs[i].name)
	}

	require.Equal(t, feeHeight, refs[0].Height)
	require.Equal(t, hashOf(t, nodeHash), refs[0].Hash, "the batcher compares this with its own best chain")
	require.Equal(t, tip, refs[0].Tip.Height)

	// The base rate is the node's P75 in sat/vB, taken as sat/kvB with the extra digits of the
	// stored percentile, clamped (the default bounds are 1 and 10,000 sat/vB).
	require.Equal(t, stats.FeeratePercentiles[indexer.FeePercentileP75Index], refs[0].BaseRate.SatPerVByte())
	require.Equal(t, refs[0].RawP75, refs[0].BaseRate)

	// A tip near the rounding boundary gives no rate. Mine up to tip % 6 == 5.
	for node.BlockCount(t)%6 != 5 {
		node.Mine(t, 1)
	}

	cfg := integrationConfig(first, addr)
	h := start(t, newClient(t, node), cfg, dbPath(t))
	waitFeeTip(t, h.db, node.BlockCount(t))

	src, err := indexer.NewFeeRateSource(h.db, newClient(t, node), indexer.FeeRateConfig{MaxFeeRate: maxRate})
	require.NoError(t, err)

	_, err = src.Reference(t.Context())
	require.ErrorIs(t, err, indexer.ErrNonActiveFeePeriod)
}

// A reorg of the tip block changes the head statistics only: the confirmed UTXOs, deposits and the
// statistics below stay as they were, and the new branch's statistics are those of its blocks.
func TestIntegrationTipReorgChangesOnlyHeadStats(t *testing.T) {
	t.Parallel()

	node := privateNode(t)
	primeFunder(t, node)

	addr := node.NewAddress(t)
	cfg := integrationConfig(node.BlockCount(t)+1, addr)
	h := start(t, newClient(t, node), cfg, dbPath(t))

	// A deposit that gets confirmed, then blocks with fees.
	node.Fund(t, addr, 300_000)

	for _, rate := range []float64{4, 9, 16, 25, 36, 49} {
		sendAtRate(t, node, rate, 2)
		node.Mine(t, 1)
	}

	tip := node.BlockCount(t)
	waitConfirmed(t, h.db, tip-confirmations+1)
	waitFeeTip(t, h.db, tip)

	// The tip block pays a deposit that the new branch will not have.
	headTxid := hashOf(t, node.Send(t, addr, 111_000))
	sendAtRate(t, node, 100, 2)
	node.Mine(t, 1)

	tip = node.BlockCount(t)
	waitFeeTip(t, h.db, tip)

	confirmed := tip - confirmations + 1
	waitConfirmed(t, h.db, confirmed)

	oldTip := feeStatsAt(t, h.db, tip)
	requireStatsMatchNode(t, node, h.db, tip)

	oldUTXOs := indexerUTXOs(t, h.db, confirmed)
	oldOutbox := outboxTxids(t, h.db)
	require.NotEmpty(t, oldOutbox, "the confirmed deposit")

	oldConfirmedStats := make([]*indexer.BlockFeeStats, 0, confirmations)
	for height := confirmed - 2; height <= confirmed; height++ {
		oldConfirmedStats = append(oldConfirmedStats, feeStatsAt(t, h.db, height))
	}

	// Replace the tip block by two empty ones (new tip + 1).
	replaceFrom(t, node, tip, 2)

	newTip := node.BlockCount(t)
	require.Equal(t, tip+1, newTip)

	waitFeeTip(t, h.db, newTip)
	requireNoFatal(t, h)

	// The tip height has another block now, with zero fee statistics (an empty block).
	replaced := feeStatsAt(t, h.db, tip)
	require.NotEqual(t, oldTip.Hash, replaced.Hash)
	require.Zero(t, replaced.TxCount)
	requireStatsMatchNode(t, node, h.db, tip)
	requireStatsMatchNode(t, node, h.db, newTip)

	// Confirmed state: unchanged (one more block may have been confirmed, which was a head block
	// of the old branch too).
	for i, old := range oldConfirmedStats {
		require.Equal(t, old, feeStatsAt(t, h.db, confirmed-2+int64(i)))
	}

	require.Equal(t, oldUTXOs, indexerUTXOs(t, h.db, confirmed))
	require.Equal(t, oldOutbox, outboxTxids(t, h.db))

	reverted, err := h.db.GetRevertedTxs()
	require.NoError(t, err)
	require.Empty(t, reverted)

	// The deposit of the orphaned block was never stored (it is in the mempool again, and the
	// empty blocks of the new branch do not include it).
	_, err = h.db.GetTx(headTxid)
	require.ErrorIs(t, err, indexer.ErrNotFound)

	for height := confirmed - 2; height <= newTip; height++ {
		requireStatsMatchNode(t, node, h.db, height)
	}
}
