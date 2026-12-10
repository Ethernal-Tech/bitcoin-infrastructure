package indexer_test

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
)

// feeTx is a one-input one-output transaction that pays fee satoshis; with witness data it weighs
// the same whatever the fee, so the fee rate of a block with only this transaction is
// fee * 4000 / feeTxWeight sat/kvB.
func feeTx(t *testing.T, fee int64) provider.BlockTx {
	t.Helper()

	btx, _ := payTx(t, []coin{freshCoin(100_000 + fee)}, wire.NewTxOut(100_000, []byte{0x51}))

	return btx
}

// feeTxWeight is the weight of a feeTx: 4 * 60 + the witness of one 3 byte item (2 marker and flag
// bytes, 1 item count, 1 item length, 3 item bytes), with a 1 byte output script.
const feeTxWeight = 4*(60+1) + 7

func rateOf(fee int64) indexer.FeeRateSatPerKvB {
	return indexer.FeeRateSatPerKvB(fee * 4000 / feeTxWeight)
}

// mineFees mines one block per fee, each with one transaction paying that fee.
func mineFees(t *testing.T, chain *fakeChain, fees ...int64) {
	t.Helper()

	for _, fee := range fees {
		chain.mine(t, feeTx(t, fee))
	}
}

func waitFeeTip(t *testing.T, db indexer.FeeStatsStorage, height int64) {
	t.Helper()

	require.Eventually(t, func() bool {
		tip, err := db.GetFeeTip()

		return err == nil && tip != nil && tip.Height == height
	}, 30*time.Second, 5*time.Millisecond, "the fee tip never reached height %d", height)
}

func feeStatsAt(t *testing.T, db indexer.FeeStatsStorage, height int64) *indexer.BlockFeeStats {
	t.Helper()

	stats, err := db.GetFeeStats(height)
	require.NoError(t, err, "height %d", height)

	return stats
}

func TestHeadView_FeeStatsExistAboveTheConfirmedHeightAndNothingElseDoes(t *testing.T) {
	t.Parallel()

	addr, script := testAddress(t, 1)
	chain := newFakeChain(t)

	dep, _ := deposit(t, script, 50_000)

	// Blocks 1..6 (the fake chain starts with an empty block 0) pay 1000+100*height; the deposit is
	// in block 5, a head block once block 6 is the tip (depth 3).
	for h := 1; h <= 6; h++ {
		if h == 5 {
			chain.mine(t, dep, feeTx(t, int64(1000+h*100)))

			continue
		}

		chain.mine(t, feeTx(t, int64(1000+h*100)))
	}

	h := start(t, chain, testConfig(addr), dbPath(t))

	waitConfirmed(t, h.db, 4)
	waitFeeTip(t, h.db, 6)

	// Statistics for the confirmed blocks 0..4 and the head blocks 5 and 6, each under its hash.
	wantTxCount := map[int64]uint32{0: 0, 1: 1, 2: 1, 3: 1, 4: 1, 5: 2, 6: 1}

	for height := int64(0); height <= 6; height++ {
		want, err := chain.GetBlockHash(t.Context(), height)
		require.NoError(t, err)

		stats := feeStatsAt(t, h.db, height)
		require.Equal(t, want, stats.Hash)
		require.Equal(t, wantTxCount[height], stats.TxCount, "height %d", height)
	}

	require.Zero(t, feeStatsAt(t, h.db, 0).P75(), "the empty block 0")
	require.Equal(t, rateOf(1100), feeStatsAt(t, h.db, 1).P75())
	require.Equal(t, rateOf(1600), feeStatsAt(t, h.db, 6).P75(), "head block")

	// The deposit in the head block is invisible to the confirmed view.
	_, err := h.db.GetTx(dep.Txid)
	require.ErrorIs(t, err, indexer.ErrNotFound)

	_, err = h.db.GetConfirmedBlockByHeight(5)
	require.ErrorIs(t, err, indexer.ErrNotFound)

	require.Empty(t, utxoOutpoints(t, h.db, 4))
	require.Empty(t, outboxTxids(t, h.db))

	// Once the deposit block is confirmed the deposit appears, and the fee statistics stay.
	chain.mine(t)
	chain.mine(t)

	waitConfirmed(t, h.db, 6)
	require.Equal(t, []indexer.Hash{dep.Txid}, outboxTxids(t, h.db))
	require.EqualValues(t, 2, feeStatsAt(t, h.db, 5).TxCount)
	require.Equal(t, rateOf(1600), feeStatsAt(t, h.db, 6).P75(), "the confirmed row has the head row's value")
}

func TestHeadView_OneDeepTipReorgChangesOnlyHeadStats(t *testing.T) {
	t.Parallel()

	addr, script := testAddress(t, 1)
	chain := newFakeChain(t)

	confirmedDep, _ := deposit(t, script, 70_000)
	headDep, _ := deposit(t, script, 90_000)

	// Blocks 1..6 pay 1000+100*height. The confirmed deposit is in block 3, the other one in the
	// head tip 6, which is replaced below.
	for h := 1; h <= 6; h++ {
		txs := []provider.BlockTx{feeTx(t, int64(1000+100*h))}

		switch h {
		case 3:
			txs = append(txs, confirmedDep)
		case 6:
			txs = append(txs, headDep)
		}

		chain.mine(t, txs...)
	}

	h := start(t, chain, testConfig(addr), dbPath(t))

	waitConfirmed(t, h.db, 4)
	waitFeeTip(t, h.db, 6)

	oldTip := feeStatsAt(t, h.db, 6)
	oldHead5 := feeStatsAt(t, h.db, 5)

	var oldConfirmed []*indexer.BlockFeeStats
	for height := int64(0); height <= 4; height++ {
		oldConfirmed = append(oldConfirmed, feeStatsAt(t, h.db, height))
	}

	oldUTXOs := utxoOutpoints(t, h.db, 4)
	require.Len(t, oldUTXOs, 1)
	oldOutbox := outboxTxids(t, h.db)
	require.Equal(t, []indexer.Hash{confirmedDep.Txid}, oldOutbox)

	// The tip block 6 is replaced by 6' and 7'. The new blocks pay other fees and do not hold the
	// deposit.
	chain.reorg(t, 1, []provider.BlockTx{feeTx(t, 5000)}, []provider.BlockTx{feeTx(t, 7000)})

	waitFeeTip(t, h.db, 7)
	waitConfirmed(t, h.db, 5)
	requireNoFatal(t, h)

	// Head statistics: the block at 6 is another block with another rate; 5 is the same block.
	newHead6 := feeStatsAt(t, h.db, 6)
	require.NotEqual(t, oldTip.Hash, newHead6.Hash)
	require.Equal(t, rateOf(5000), newHead6.P75())
	require.NotEqual(t, oldTip.P75(), newHead6.P75())
	require.Equal(t, rateOf(7000), feeStatsAt(t, h.db, 7).P75())

	// Block 5 was a head block and is confirmed now, with the statistics it had.
	require.Equal(t, oldHead5, feeStatsAt(t, h.db, 5))

	// The confirmed state below is untouched.
	for height, old := range oldConfirmed {
		require.Equal(t, old, feeStatsAt(t, h.db, int64(height)), "height %d", height)
	}

	require.Equal(t, oldUTXOs, utxoOutpoints(t, h.db, 4))
	require.Equal(t, oldOutbox, outboxTxids(t, h.db))

	reverted, err := h.db.GetRevertedTxs()
	require.NoError(t, err)
	require.Empty(t, reverted, "nothing confirmed was reverted")

	_, err = h.db.GetTx(headDep.Txid)
	require.ErrorIs(t, err, indexer.ErrNotFound, "a deposit of an orphaned head block never shows up")
}

func TestHeadView_IndexersStartedAtDifferentHeightsAgreeOnTheBaseRate(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)
	chain := newFakeChain(t)

	// Blocks 1..15 pay 1000+100*height. With the default window (threshold 6, offset 1) the tip 15
	// gives H_fee = 11, the block that paid 2100.
	for h := 1; h <= 15; h++ {
		chain.mine(t, feeTx(t, int64(1000+100*h)))
	}

	type run struct {
		name  string
		start int64
		depth uint
	}

	// Depth 3 stores block 11 as a confirmed block (tip 15 confirms 13), depth 6 keeps it in the
	// head view (tip 15 confirms 10).
	runs := []run{
		{"from genesis, depth 3", 0, 3}, {"from 9, depth 3", 9, 3},
		{"from genesis, depth 6", 0, 6}, {"from 9, depth 6", 9, 6}, {"from 11, depth 6", 11, 6},
	}

	refs := make([]*indexer.FeeReference, 0, len(runs))

	for _, r := range runs {
		cfg := testConfig(addr)
		cfg.StartHeight, cfg.ConfirmationBlockCount = r.start, r.depth

		h := start(t, chain, cfg, dbPath(t))

		waitFeeTip(t, h.db, 15)

		src, err := indexer.NewFeeRateSource(h.db, chain, indexer.FeeRateConfig{MaxFeeRate: maxRate})
		require.NoError(t, err)

		ref, err := src.Reference(t.Context())
		require.NoError(t, err, r.name)

		refs = append(refs, ref)
	}

	want := &indexer.FeeReference{
		Tip: refs[0].Tip, Height: 11, Hash: refs[0].Hash, RawP75: rateOf(2100), BaseRate: rateOf(2100),
	}

	wantHash, err := chain.GetBlockHash(t.Context(), 11)
	require.NoError(t, err)

	want.Hash = wantHash
	want.Window = []indexer.BlockPoint{{Height: 11, Hash: wantHash}}
	want.Tip.Height = 15

	// Whether H_fee is a confirmed block depends on the depth only: 11 is confirmed at depth 3 (tip
	// 15 confirms 13) and a head block at depth 6 (confirms 10).
	for i, ref := range refs {
		require.Equal(t, runs[i].depth == 3, ref.Confirmed, runs[i].name)

		ref.Confirmed = false
		require.Equal(t, want, ref, runs[i].name)
	}

	// An indexer that starts above H_fee has no statistics for it and says so.
	cfg := testConfig(addr)
	cfg.StartHeight = 12

	late := start(t, chain, cfg, dbPath(t))
	waitFeeTip(t, late.db, 15)

	src, err := indexer.NewFeeRateSource(late.db, chain, indexer.FeeRateConfig{MaxFeeRate: maxRate})
	require.NoError(t, err)

	ref, err := src.Reference(t.Context())
	require.ErrorIs(t, err, indexer.ErrHeightNotIndexed)
	require.Nil(t, ref)
}

func TestHeadView_RestartRecomputesTheHeadStatsOnTheNodesChain(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)
	chain := newFakeChain(t)
	path := dbPath(t)

	mineFees(t, chain, 1000, 1100, 1200, 1300, 1400, 1500) // 1..6

	h := start(t, chain, testConfig(addr), path)
	waitConfirmed(t, h.db, 4)
	waitFeeTip(t, h.db, 6)

	oldHead := feeStatsAt(t, h.db, 6)

	h.stop()

	// While the indexer is down a block at 6 is replaced and the chain grows to 7.
	chain.reorg(t, 1, []provider.BlockTx{feeTx(t, 9000)}, []provider.BlockTx{feeTx(t, 9100)})

	h = start(t, chain, testConfig(addr), path)
	waitFeeTip(t, h.db, 7)
	waitConfirmed(t, h.db, 5)

	newHead := feeStatsAt(t, h.db, 6)
	require.NotEqual(t, oldHead.Hash, newHead.Hash, "no statistics of the orphaned block survive a restart")
	require.Equal(t, rateOf(9000), newHead.P75())

	want, err := chain.GetBlockHash(t.Context(), 6)
	require.NoError(t, err)
	require.Equal(t, want, newHead.Hash)
}

func TestHeadView_MissingPrevoutsOfAHeadBlockStoreNothingAndRecover(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)
	chain := newFakeChain(t)

	mineFees(t, chain, 1000, 1100, 1200) // 1..3

	h := start(t, chain, testConfig(addr), dbPath(t))
	waitFeeTip(t, h.db, 3)

	chain.setMissingPrevouts(true)
	mineFees(t, chain, 1400)

	fetches := chain.blockFetches()

	require.Eventually(t, func() bool { return chain.blockFetches() > fetches+3 }, 10*time.Second, time.Millisecond)

	_, err := h.db.GetFeeStats(4)
	require.ErrorIs(t, err, indexer.ErrFeeStatsUnavailable, "no partial statistics")

	tip, err := h.db.GetFeeTip()
	require.NoError(t, err)
	require.EqualValues(t, 3, tip.Height, "the tip does not move past a block without statistics")

	chain.setMissingPrevouts(false)
	waitFeeTip(t, h.db, 4)
	require.Equal(t, rateOf(1400), feeStatsAt(t, h.db, 4).P75())
}

func TestHeadView_WithoutConfirmationsThereIsNoHeadAndTheTipIsConfirmed(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)
	chain := newFakeChain(t)

	mineFees(t, chain, 1000, 1100, 1200) // 1..3

	cfg := testConfig(addr)
	cfg.ConfirmationBlockCount = 1

	h := start(t, chain, cfg, dbPath(t))
	waitConfirmed(t, h.db, 3)
	waitFeeTip(t, h.db, 3)

	require.Equal(t, rateOf(1200), feeStatsAt(t, h.db, 3).P75(), "stored as a confirmed block, there is no head")

	h.stop()

	chain.reorg(t, 1, []provider.BlockTx{feeTx(t, 3000)}) // 3' and 4', the node's best chain

	h2 := start(t, chain, cfg, dbPath(t))
	waitFeeTip(t, h2.db, 4)

	require.Equal(t, rateOf(3000), feeStatsAt(t, h2.db, 3).P75())
}

func TestHeadView_DeepReorgRevertReplacesConfirmedStats(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)
	chain := newFakeChain(t)

	mineFees(t, chain, 1000, 1100, 1200, 1300, 1400, 1500) // 1..6, confirmed through 4

	cfg := testConfig(addr)
	cfg.DeepReorgPolicy = indexer.DeepReorgRevert

	h := start(t, chain, cfg, dbPath(t))
	waitConfirmed(t, h.db, 4)
	waitFeeTip(t, h.db, 6)

	// Blocks 3..6 are replaced by 3'..7'.
	chain.reorg(t, 4,
		[]provider.BlockTx{feeTx(t, 4000)}, []provider.BlockTx{feeTx(t, 4100)},
		[]provider.BlockTx{feeTx(t, 4200)}, []provider.BlockTx{feeTx(t, 4300)}, []provider.BlockTx{feeTx(t, 4400)})

	waitFeeTip(t, h.db, 7)
	waitConfirmed(t, h.db, 5)
	requireNoFatal(t, h)

	require.Equal(t, rateOf(1100), feeStatsAt(t, h.db, 2).P75(), "below the fork")

	for i, fee := range []int64{4000, 4100, 4200, 4300, 4400} {
		height := int64(3 + i)
		got := feeStatsAt(t, h.db, height)

		want, err := chain.GetBlockHash(t.Context(), height)
		require.NoError(t, err)
		require.Equal(t, want, got.Hash, "height %d", height)
		require.Equal(t, rateOf(fee), got.P75(), "height %d", height)
	}
}
