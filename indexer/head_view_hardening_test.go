package indexer_test

import (
	"context"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
)

// driven is a BlockIndexer that a test feeds by hand, without a syncer.
type driven struct {
	chain *fakeChain
	db    indexer.Database
	idx   *indexer.BlockIndexer
	fee   indexer.FeeStatsStorage
}

func drive(t *testing.T, chain *fakeChain, cfg indexer.BlockIndexerConfig) *driven {
	t.Helper()

	db := openDB(t, dbPath(t))
	t.Cleanup(func() { _ = db.Close() })

	idx, err := indexer.NewBlockIndexer(cfg, db, nil, hclog.NewNullLogger())
	require.NoError(t, err)

	_, err = idx.Reset()
	require.NoError(t, err)

	return &driven{chain: chain, db: db, idx: idx, fee: db}
}

func (d *driven) header(t *testing.T, height int64) indexer.BlockHeader {
	t.Helper()

	hash, err := d.chain.GetBlockHash(t.Context(), height)
	require.NoError(t, err)

	header, err := d.chain.GetBlockHeader(t.Context(), hash)
	require.NoError(t, err)

	var prev indexer.Hash
	if header.PrevHash != nil {
		prev = *header.PrevHash
	}

	return indexer.BlockHeader{Height: height, Hash: hash, PrevHash: prev, Time: header.Time}
}

func (d *driven) point(t *testing.T, height int64) indexer.BlockPoint {
	t.Helper()

	return d.header(t, height).Point()
}

func (d *driven) forward(t *testing.T, from, to int64) {
	t.Helper()

	for height := from; height <= to; height++ {
		require.NoError(t, d.idx.RollForward(d.header(t, height), retrieverOf(d.chain)))
	}
}

func (d *driven) requireNoStatsAbove(t *testing.T, height, to int64) {
	t.Helper()

	for h := height + 1; h <= to; h++ {
		_, err := d.fee.GetFeeStats(h)
		require.ErrorIs(t, err, indexer.ErrFeeStatsUnavailable, "height %d", h)
	}

	tip, err := d.fee.GetFeeTip()
	require.NoError(t, err)
	require.Equal(t, height, tip.Height, "the fee tip is the common ancestor")
}

// A roll backward to a block of the queue, to the latest confirmed block, or to a re-anchored
// block removes the head statistics above it, and when the new branch then fails to roll forward
// nothing of the old branch is served.
func TestHeadView_RollBackwardDeletesTheOldBranchStatsOnEveryPath(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)

	newChain := func() *fakeChain {
		chain := newFakeChain(t)
		mineFees(t, chain, 1000, 1100, 1200, 1300, 1400, 1500, 1600, 1700) // 1..8

		return chain
	}

	cfg := testConfig(addr)
	cfg.ConfirmationBlockCount = 4 // tip 8 confirms 5; the queue holds 6, 7, 8

	t.Run("to a block of the queue", func(t *testing.T) {
		t.Parallel()

		d := drive(t, newChain(), cfg)
		d.forward(t, 0, 8)

		_, err := d.fee.GetFeeStats(8)
		require.NoError(t, err)

		require.NoError(t, d.idx.RollBackward(d.point(t, 6)))
		d.requireNoStatsAbove(t, 6, 8)

		got, err := d.fee.GetFeeStats(6)
		require.NoError(t, err, "the ancestor keeps its row")
		require.Equal(t, rateOf(1500), got.P75())
	})

	t.Run("to the latest confirmed block", func(t *testing.T) {
		t.Parallel()

		d := drive(t, newChain(), cfg)
		d.forward(t, 0, 8)

		require.NoError(t, d.idx.RollBackward(d.point(t, 5)))
		d.requireNoStatsAbove(t, 5, 8)

		_, err := d.fee.GetFeeStats(5)
		require.NoError(t, err, "the confirmed row stays")
	})

	t.Run("to a re-anchored block", func(t *testing.T) {
		t.Parallel()

		chain := newChain()
		reanchor := cfg
		reanchor.StartHeight = 3

		d := drive(t, chain, reanchor)
		anchor := d.point(t, 2)

		require.NoError(t, d.idx.RollBackward(anchor)) // the anchor's hash is known now
		d.forward(t, 3, 5)                             // three head blocks, nothing confirmed

		tip, err := d.fee.GetFeeTip()
		require.NoError(t, err)
		require.EqualValues(t, 5, tip.Height)

		// The block below the start height is replaced: the new anchor has another hash.
		require.NoError(t, d.idx.RollBackward(indexer.BlockPoint{Height: 2, Hash: indexer.Hash{0xAA}}))

		tip, err = d.fee.GetFeeTip()
		require.NoError(t, err)
		require.Nil(t, tip, "no head statistics, nothing confirmed")
	})

	t.Run("a failing roll forward afterwards leaves no row", func(t *testing.T) {
		t.Parallel()

		d := drive(t, newChain(), cfg)
		d.forward(t, 0, 8)

		require.NoError(t, d.idx.RollBackward(d.point(t, 6)))

		// The new block 7 cannot be fetched (the node moved again): no statistics, no stall.
		err := d.idx.RollForward(d.header(t, 7), failingRetriever{provider.ErrNotOnBestChain})
		require.NoError(t, err)

		d.requireNoStatsAbove(t, 6, 8)
	})
}

type failingRetriever struct{ err error }

func (r failingRetriever) GetBlock(indexer.BlockHeader) (*provider.Block, error) { return nil, r.err }

// A fatal roll backward (a deep reorg under the fatal policy, a pinned start hash) deletes the head
// statistics before it returns, so an indexer that halted does not serve orphaned blocks.
func TestHeadView_FatalRollBackwardDeletesTheHeadStats(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)

	newChain := func() *fakeChain {
		chain := newFakeChain(t)
		mineFees(t, chain, 1000, 1100, 1200, 1300, 1400, 1500) // 1..6

		return chain
	}

	t.Run("deep reorg", func(t *testing.T) {
		t.Parallel()

		d := drive(t, newChain(), testConfig(addr)) // depth 3: confirmed 4, heads 5 and 6
		d.forward(t, 0, 6)

		_, err := d.fee.GetFeeStats(6)
		require.NoError(t, err)

		err = d.idx.RollBackward(d.point(t, 2))
		require.ErrorIs(t, err, indexer.ErrDeepReorg)
		require.ErrorIs(t, err, indexer.ErrBlockIndexerFatal)

		d.requireNoStatsAbove(t, 4, 6)
	})

	t.Run("pinned start hash", func(t *testing.T) {
		t.Parallel()

		chain := newChain()

		cfg := testConfig(addr)
		cfg.StartHeight = 3
		cfg.StartHash = func() string {
			hash, err := chain.GetBlockHash(t.Context(), 3)
			require.NoError(t, err)

			return hash.String()
		}()

		d := drive(t, chain, cfg)
		d.forward(t, 3, 6) // confirmed 3 and 4... depth 3: tip 6 confirms 4

		err := d.idx.RollBackward(indexer.BlockPoint{Height: 1, Hash: indexer.Hash{9}})
		require.ErrorIs(t, err, indexer.ErrBlockIndexerFatal)

		d.requireNoStatsAbove(t, 4, 6)
	})

	t.Run("a block that is neither confirmed nor queued", func(t *testing.T) {
		t.Parallel()

		d := drive(t, newChain(), testConfig(addr))
		d.forward(t, 0, 6)

		err := d.idx.RollBackward(indexer.BlockPoint{Height: 50, Hash: indexer.Hash{9}})
		require.ErrorIs(t, err, indexer.ErrBlockIndexerFatal)

		d.requireNoStatsAbove(t, 4, 6)
	})
}

// headFailureChain makes the first getblock of every block fail (a head fetch that the node cannot
// serve), and counts the calls.
type headFailureChain struct {
	*fakeChain

	err error

	mu    sync.Mutex
	calls map[indexer.Hash]int
}

func (c *headFailureChain) GetBlock(ctx context.Context, hash indexer.Hash) (*provider.Block, error) {
	c.mu.Lock()
	c.calls[hash]++
	first := c.calls[hash] == 1
	c.mu.Unlock()

	if first {
		return nil, c.err
	}

	return c.fakeChain.GetBlock(ctx, hash)
}

// A head block whose statistics cannot be computed is logged and alerted, has no row (the fee rate
// then fails closed), and does not stop the confirmed chain from being indexed.
func TestHeadView_HeadFailureDoesNotStallTheConfirmedChain(t *testing.T) {
	t.Parallel()

	for name, cause := range map[string]error{
		"not on the best chain": provider.ErrNotOnBestChain,
		"missing prevouts":      provider.ErrPrevoutsUnavailable,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			addr, _ := testAddress(t, 1)
			chain := newFakeChain(t)
			mineFees(t, chain, 1000, 1100, 1200, 1300, 1400, 1500) // 1..6

			wrapped := &headFailureChain{fakeChain: chain, err: cause, calls: map[indexer.Hash]int{}}
			h := start(t, wrapped, testConfig(addr), dbPath(t))

			waitConfirmed(t, h.db, 4)
			requireNoFatal(t, h)

			// The head blocks 5 and 6 have no rows, so the fee tip stays at the confirmed block.
			_, err := h.db.GetFeeStats(6)
			require.ErrorIs(t, err, indexer.ErrFeeStatsUnavailable)

			tip, err := h.db.GetFeeTip()
			require.NoError(t, err)
			require.EqualValues(t, 4, tip.Height)

			src, err := indexer.NewFeeRateSource(h.db, nil, indexer.FeeRateConfig{MaxFeeRate: maxRate})
			require.NoError(t, err)

			_, err = src.Reference(t.Context())
			require.Error(t, err, "closed, no default rate")

			// The confirmed blocks have their statistics, computed when they were confirmed.
			require.Equal(t, rateOf(1200), feeStatsAt(t, h.db, 3).P75())

			select {
			case alert := <-h.syncer.AlertCh():
				require.ErrorIs(t, alert, indexer.ErrHeadFeeStatsUnavailable)
				require.ErrorIs(t, alert, cause)
				require.NotErrorIs(t, alert, indexer.ErrBlockIndexerFatal)
			case <-time.After(10 * time.Second):
				require.FailNow(t, "no alert")
			}
		})
	}
}

// Catching up from far below the tip does not fetch every block twice: only the blocks within
// FeeStatsLookback of the node's tip are fetched as head blocks, and only they get statistics.
func TestHeadView_CatchUpFetchesHeadBlocksNearTheTipOnly(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)
	chain := newFakeChain(t)

	for range 199 {
		chain.mine(t) // blocks 1..199
	}

	cfg := testConfig(addr) // depth 3, lookback 64
	h := start(t, chain, cfg, dbPath(t))

	waitConfirmed(t, h.db, 197)
	waitFeeTip(t, h.db, 199)

	// 198 confirmed blocks (0..197) are fetched once each; of the 200 blocks only the 65 within 64
	// blocks of the tip (135..199) are fetched a second time. Without the lookback it would be 398.
	require.Equal(t, 198+65, chain.blockFetches())

	_, err := h.db.GetFeeStats(100)
	require.ErrorIs(t, err, indexer.ErrFeeStatsUnavailable, "far below the tip: not kept")

	for _, height := range []int64{135, 190, 197, 199} {
		feeStatsAt(t, h.db, height)
	}

	_, err = h.db.GetFeeStats(134)
	require.ErrorIs(t, err, indexer.ErrFeeStatsUnavailable)
}

// The statistics of confirmed blocks older than FeeStatsRetention are deleted with the block write.
func TestHeadView_OldConfirmedStatsArePruned(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)
	chain := newFakeChain(t)
	mineFees(t, chain, 1000, 1100, 1200, 1300, 1400, 1500, 1600, 1700, 1800, 1900) // 1..10

	cfg := testConfig(addr)
	cfg.FeeStatsRetention = 3 // tip 10 confirms 8: heights 5..8 stay

	h := start(t, chain, cfg, dbPath(t))
	waitConfirmed(t, h.db, 8)

	for height := int64(0); height <= 4; height++ {
		_, err := h.db.GetFeeStats(height)
		require.ErrorIs(t, err, indexer.ErrFeeStatsUnavailable, "height %d", height)
	}

	for height := int64(5); height <= 10; height++ {
		feeStatsAt(t, h.db, height)
	}

	_, err := h.db.GetConfirmedBlockByHeight(2)
	require.NoError(t, err, "only the statistics are pruned, the blocks stay")
}

// coreRates mirrors getblockstats: sat/vB per transaction (fee * 4 / weight, rounded down) with its
// weight, sorted; percentile p is the first pair whose cumulative weight reaches total * p / 100,
// compared with doubles as Core does.
func corePercentiles(pairs [][2]int64) [5]int64 {
	slices.SortFunc(pairs, func(a, b [2]int64) int {
		if a[0] != b[0] {
			return int(a[0] - b[0])
		}

		return int(a[1] - b[1])
	})

	var total int64
	for _, p := range pairs {
		total += p[1]
	}

	tw := float64(total)
	thresholds := [5]float64{tw / 10.0, tw / 4.0, tw / 2.0, (tw * 3.0) / 4.0, (tw * 9.0) / 10.0}

	var (
		out  [5]int64
		next int
		cum  int64
	)

	for _, p := range pairs {
		cum += p[1]

		for next < 5 && float64(cum) >= thresholds[next] {
			out[next] = p[0]
			next++
		}
	}

	for ; next < 5; next++ {
		out[next] = pairs[len(pairs)-1][0]
	}

	return out
}

// Transactions of one sat/vB class have different sat/kvB rates and weights; the percentile that
// falls inside the class is one of them, and floor(P / 1000) must be the class Core reports.
func TestComputeBlockFeeStats_AgreesWithCoreOnClassesOfEqualSatPerVByte(t *testing.T) {
	t.Parallel()

	// A fixed block: 4 transactions in class 5 (5.0 .. 5.9 sat/vB), one each in 1, 9 and two in 2: P50, P75
	// and P90 fall inside class 5 (5.0 .. 5.9 sat/vB).
	fixed := []struct{ weight, fee int64 }{
		{400, 200}, {1200, 600}, {800, 1000}, {2000, 2900}, {600, 750}, {1000, 1250}, {400, 100}, {400, 900},
	}

	txs := make([]provider.BlockTx, 0, len(fixed))
	pairs := make([][2]int64, 0, len(fixed))

	for _, f := range fixed {
		txs = append(txs, scoredTx(t, f.weight, f.fee))
		pairs = append(pairs, [2]int64{f.fee * 4 / f.weight, f.weight})
	}

	stats, err := indexer.ComputeBlockFeeStats(blockOf(txs...))
	require.NoError(t, err)

	want := corePercentiles(slices.Clone(pairs))
	require.Equal(t, [5]int64{2, 2, 5, 5, 5}, want, "the vector is in the intended shape")

	for i := range want {
		require.Equal(t, want[i], stats.FeeRatePercentiles[i].SatPerVByte(), "percentile %d", i)
	}

	require.NotZero(t, stats.P75()%1000, "inside the class the rate is finer than sat/vB")

	// Many random blocks, with the reference as the oracle.
	rng := rand.New(rand.NewPCG(7, 11))

	for round := range 300 {
		count := 1 + rng.IntN(20)
		block := make([]provider.BlockTx, 0, count)
		ref := make([][2]int64, 0, count)

		for range count {
			scriptLen := int64(1 + rng.IntN(200))
			weight := 4 * (60 + scriptLen)
			class := int64(1 + rng.IntN(4)) // few classes, so most percentiles fall inside one
			fee := class*weight/4 + rng.Int64N(weight/4)

			block = append(block, scoredTx(t, weight, fee))
			ref = append(ref, [2]int64{fee * 4 / weight, weight})
		}

		got, err := indexer.ComputeBlockFeeStats(blockOf(block...))
		require.NoError(t, err)

		want := corePercentiles(ref)

		for i := range want {
			require.Equal(t, want[i], got.FeeRatePercentiles[i].SatPerVByte(), "round %d percentile %d", round, i)
		}
	}
}
