package indexer_test

import (
	"context"
	"errors"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	indexerbbolt "github.com/Ethernal-Tech/bitcoin-infrastructure/indexer/db/bbolt"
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

func (c *headFailureChain) GetBlockAtHeight(ctx context.Context, hash indexer.Hash, height int64) (*provider.Block, error) {
	c.mu.Lock()
	c.calls[hash]++
	first := c.calls[hash] == 1
	c.mu.Unlock()

	if first {
		return nil, c.err
	}

	return c.fakeChain.GetBlockAtHeight(ctx, hash, height)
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

			// The first head fetch of every block failed; the rows are filled in by the retries, and the
			// confirmed blocks have their statistics in any case.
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

	for range 399 {
		chain.mine(t) // blocks 1..399
	}

	cfg := testConfig(addr) // depth 3
	cfg.FeeStatsLookback = indexer.MinFeeStatsLookback(cfg.ConfirmationBlockCount)
	require.EqualValues(t, 183, cfg.FeeStatsLookback)

	h := start(t, chain, cfg, dbPath(t))

	waitConfirmed(t, h.db, 397)
	waitFeeTip(t, h.db, 399)

	// 398 confirmed blocks (0..397) are fetched once each; of the 400 blocks only the 184 within 183
	// blocks of the tip (216..399) are fetched a second time. Without the lookback it would be 798.
	require.Equal(t, 398+184, chain.blockFetches())

	_, err := h.db.GetFeeStats(100)
	require.ErrorIs(t, err, indexer.ErrFeeStatsUnavailable, "far below the tip: not kept")

	for _, height := range []int64{216, 300, 397, 399} {
		feeStatsAt(t, h.db, height)
	}

	_, err = h.db.GetFeeStats(215)
	require.ErrorIs(t, err, indexer.ErrFeeStatsUnavailable)
}

// The statistics of confirmed blocks older than FeeStatsRetention are deleted with the block write.
func TestHeadView_OldConfirmedStatsArePruned(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)
	chain := newFakeChain(t)

	for range 260 {
		chain.mine(t) // blocks 1..260
	}

	cfg := testConfig(addr)
	cfg.FeeStatsLookback = indexer.MinFeeStatsLookback(cfg.ConfirmationBlockCount) // 183
	cfg.FeeStatsRetention = 190

	h := start(t, chain, cfg, dbPath(t))
	waitConfirmed(t, h.db, 258)

	// Blocks 77..258 are within the lookback of the tip 260 and got statistics; older ones never did.
	feeStatsAt(t, h.db, 77)

	_, err := h.db.GetFeeStats(76)
	require.ErrorIs(t, err, indexer.ErrFeeStatsUnavailable)

	// 30 more blocks: confirmed 288 keeps exactly 190 rows, 99..288, the ones below are pruned.
	for range 30 {
		chain.mine(t)
	}

	waitConfirmed(t, h.db, 288)

	for _, height := range []int64{77, 90, 98} {
		_, err := h.db.GetFeeStats(height)
		require.ErrorIs(t, err, indexer.ErrFeeStatsUnavailable, "height %d is pruned", height)
	}

	for _, height := range []int64{99, 150, 288} {
		feeStatsAt(t, h.db, height)
	}

	_, err = h.db.GetConfirmedBlockByHeight(90)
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

// A head block that has no statistics (its first fetch failed) gets them on the next roll forward,
// before it is confirmed, and the failure is alerted once.
func TestHeadView_MissingHeadStatsAreRetriedOnTheNextBlock(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)
	chain := newFakeChain(t)
	mineFees(t, chain, 1000, 1100, 1200, 1300, 1400, 1500, 1600, 1700) // 1..8

	cfg := testConfig(addr)
	cfg.ConfirmationBlockCount = 4 // the queue holds three blocks

	d := drive(t, chain, cfg)

	var (
		mu     sync.Mutex
		alerts []error
	)

	d.idx.SetAlertFunc(func(err error) {
		mu.Lock()
		defer mu.Unlock()

		alerts = append(alerts, err)
	})

	d.forward(t, 0, 2)

	// Block 3 is a head block whose fetch fails (the block it confirms, 0, is fetched fine).
	failing := map[indexer.Hash]bool{d.header(t, 3).Hash: true}

	require.NoError(t, d.idx.RollForward(d.header(t, 3), selectiveRetriever{retrieverOf(chain), failing}))

	_, err := d.fee.GetFeeStats(3)
	require.ErrorIs(t, err, indexer.ErrFeeStatsUnavailable)

	// Block 4 fails to fetch as well; block 3 is tried again, fails again, and is not alerted twice.
	failing[d.header(t, 4).Hash] = true

	require.NoError(t, d.idx.RollForward(d.header(t, 4), selectiveRetriever{retrieverOf(chain), failing}))

	mu.Lock()
	require.Len(t, alerts, 2, "one alert for each of the blocks 3 and 4")
	mu.Unlock()

	// The node answers again: block 5 arrives and the rows of 3 and 4 are filled in, while they are
	// still head blocks (the confirmed block is 2).
	d.forward(t, 5, 5)

	confirmed, err := d.db.GetLatestConfirmedPoint()
	require.NoError(t, err)
	require.EqualValues(t, 2, confirmed.Height)

	require.Equal(t, rateOf(1200), feeStatsAt(t, d.fee, 3).P75())
	require.Equal(t, rateOf(1300), feeStatsAt(t, d.fee, 4).P75())
	require.Equal(t, rateOf(1400), feeStatsAt(t, d.fee, 5).P75())

	mu.Lock()
	require.Len(t, alerts, 2, "no new alert when the retry succeeds")
	mu.Unlock()
}

// selectiveRetriever fails to give the blocks whose hash is in failing.
type selectiveRetriever struct {
	inner   chainRetriever
	failing map[indexer.Hash]bool
}

func (r selectiveRetriever) GetBlock(h indexer.BlockHeader) (*provider.Block, error) {
	if r.failing[h.Hash] {
		return nil, provider.ErrNotOnBestChain
	}

	return r.inner.GetBlock(h)
}

// failingRevertDB is a database whose RevertTo fails.
type failingRevertDB struct {
	*indexerbbolt.BBoltDatabase
}

func (failingRevertDB) RevertTo(indexer.BlockPoint) error { return errors.New("disk full") }

// When the revert of a deep reorg fails the indexer halts, and it must not keep serving the head
// statistics of the branch the node left.
func TestHeadView_FailedRevertDeletesTheHeadStats(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)
	chain := newFakeChain(t)
	mineFees(t, chain, 1000, 1100, 1200, 1300, 1400, 1500) // 1..6

	db := failingRevertDB{openDB(t, dbPath(t))}
	t.Cleanup(func() { _ = db.Close() })

	cfg := testConfig(addr)
	cfg.DeepReorgPolicy = indexer.DeepReorgRevert

	idx, err := indexer.NewBlockIndexer(cfg, db, nil, hclog.NewNullLogger())
	require.NoError(t, err)

	d := &driven{chain: chain, db: db, idx: idx, fee: db}

	_, err = idx.Reset()
	require.NoError(t, err)

	d.forward(t, 0, 6) // confirmed 4, heads 5 and 6

	err = idx.RollBackward(d.point(t, 2))
	require.ErrorIs(t, err, indexer.ErrBlockIndexerFatal)
	require.ErrorContains(t, err, "disk full")

	d.requireNoStatsAbove(t, 4, 6)
}

func TestBlockIndexer_FeeStatsLookbackAndRetentionAreValidated(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)

	require.EqualValues(t, 6+12+144+12+12, indexer.MinFeeStatsLookback(6))
	require.EqualValues(t, 1000+12+144+12+12, indexer.MinFeeStatsLookback(1000))

	// What a FeeRateConfig accepts at most fits the floor: the two cannot disagree.
	worst := indexer.FeeRateConfig{
		HeightRoundingThreshold: indexer.MaxFeeHeightRoundingThreshold, TipOffset: indexer.MaxFeeTipOffset,
		MaxTipLag: indexer.MaxFeeTipLag, Window: indexer.MaxFeeWindow, MaxFeeRate: maxRate,
	}.WithDefaults()
	require.NoError(t, worst.Validate())
	require.LessOrEqual(t, worst.HeightRoundingThreshold+worst.TipOffset+worst.MaxTipLag+uint64(worst.Window),
		indexer.MinFeeStatsLookback(0))

	floor := indexer.MinFeeStatsLookback(3)

	tests := map[string]struct {
		lookback, retention uint64
		ok                  bool
	}{
		"defaults":                 {0, 0, true},
		"the floor":                {floor, floor, true},
		"below the floor":          {floor - 1, 2016, false},
		"retention below lookback": {floor + 10, floor + 9, false},
		"large lookback":           {5000, 0, true}, // the default retention follows it
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cfg := testConfig(addr)
			cfg.FeeStatsLookback, cfg.FeeStatsRetention = tt.lookback, tt.retention

			idx, err := indexer.NewBlockIndexer(cfg, openDB(t, dbPath(t)), nil, nil)
			if !tt.ok {
				require.ErrorIs(t, err, indexer.ErrInvalidConfig)

				return
			}

			require.NoError(t, err)
			require.GreaterOrEqual(t, idx.Config().FeeStatsLookback, floor)
			require.GreaterOrEqual(t, idx.Config().FeeStatsRetention, idx.Config().FeeStatsLookback)
		})
	}
}

// noFeeStatsDB hides the fee statistics methods of a database.
type noFeeStatsDB struct{ indexer.Database }

func TestBlockIndexer_WarnsOnceWhenTheDatabaseKeepsNoFeeStats(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)

	var out syncBuffer

	logger := hclog.New(&hclog.LoggerOptions{Output: &out, Level: hclog.Warn})

	_, err := indexer.NewBlockIndexer(testConfig(addr), noFeeStatsDB{openDB(t, dbPath(t))}, nil, logger)
	require.NoError(t, err)
	require.Contains(t, out.String(), "keeps no fee statistics")

	var quiet syncBuffer

	_, err = indexer.NewBlockIndexer(testConfig(addr), openDB(t, dbPath(t)), nil,
		hclog.New(&hclog.LoggerOptions{Output: &quiet, Level: hclog.Warn}))
	require.NoError(t, err)
	require.NotContains(t, quiet.String(), "fee statistics")
}

// flakySaveDB is a database whose SaveHeadFeeStats fails for the first failures calls.
type flakySaveDB struct {
	*indexerbbolt.BBoltDatabase

	mu       sync.Mutex
	failures int
	calls    int
}

func (d *flakySaveDB) SaveHeadFeeStats(stats *indexer.BlockFeeStats) error {
	d.mu.Lock()
	d.calls++
	fail := d.failures > 0

	if fail {
		d.failures--
	}
	d.mu.Unlock()

	if fail {
		return errors.New("disk is busy")
	}

	return d.BBoltDatabase.SaveHeadFeeStats(stats)
}

// A head row whose write failed is written by the retry: the statistics are not taken for stored
// before the database accepted them.
func TestHeadView_FailedHeadRowWriteIsRetried(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)
	chain := newFakeChain(t)
	mineFees(t, chain, 1000, 1100, 1200, 1300, 1400, 1500)

	db := &flakySaveDB{BBoltDatabase: openDB(t, dbPath(t)), failures: 1}
	t.Cleanup(func() { _ = db.Close() })

	cfg := testConfig(addr)
	cfg.ConfirmationBlockCount = 4

	idx, err := indexer.NewBlockIndexer(cfg, db, nil, hclog.NewNullLogger())
	require.NoError(t, err)

	d := &driven{chain: chain, db: db, idx: idx, fee: db}

	_, err = idx.Reset()
	require.NoError(t, err)

	var alerts []error

	idx.SetAlertFunc(func(err error) { alerts = append(alerts, err) })

	d.forward(t, 0, 0) // the row write of block 0 fails

	_, err = d.fee.GetFeeStats(0)
	require.ErrorIs(t, err, indexer.ErrFeeStatsUnavailable)
	require.Len(t, alerts, 1)
	require.ErrorIs(t, alerts[0], indexer.ErrHeadFeeStatsUnavailable)

	d.forward(t, 1, 1) // the retry writes it

	require.Equal(t, rateOf(0), feeStatsAt(t, d.fee, 0).P75(), "block 0 is the empty genesis block")
	require.Equal(t, rateOf(1000), feeStatsAt(t, d.fee, 1).P75())
	require.Len(t, alerts, 1, "the retry succeeded: no second alert")

	db.mu.Lock()
	defer db.mu.Unlock()

	require.Equal(t, 3, db.calls, "failed write, its retry, block 1")
}

// A block whose statistics fail on every attempt is retried with a growing wait, not at every roll
// forward: the node is not asked for it again and again.
func TestHeadView_PersistentlyFailingBlockIsRetriedWithBackoff(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)
	chain := newFakeChain(t)

	for range 28 {
		chain.mine(t) // blocks 1..28
	}

	cfg := testConfig(addr)
	cfg.ConfirmationBlockCount = 30 // blocks 0..28 stay in the queue

	d := drive(t, chain, cfg)

	bad := d.header(t, 5).Hash
	counter := &countingRetriever{inner: retrieverOf(chain), failing: map[indexer.Hash]bool{bad: true},
		calls: map[indexer.Hash]int{}}

	for height := int64(0); height <= 28; height++ {
		require.NoError(t, d.idx.RollForward(d.header(t, height), counter))
	}

	// Attempts at the join (roll 6) and 1, 2, 4, 8 and 16 roll forwards later: the waits are 1, 1, 2,
	// 4, 8 and 16 roll forwards. Without a backoff there would be 24.
	require.Equal(t, 6, counter.calls[bad])

	_, err := d.fee.GetFeeStats(5)
	require.ErrorIs(t, err, indexer.ErrFeeStatsUnavailable)

	// The others were fetched once.
	require.Equal(t, 1, counter.calls[d.header(t, 4).Hash])
}

type countingRetriever struct {
	inner   chainRetriever
	failing map[indexer.Hash]bool
	calls   map[indexer.Hash]int
}

func (r *countingRetriever) GetBlock(h indexer.BlockHeader) (*provider.Block, error) {
	r.calls[h.Hash]++

	if r.failing[h.Hash] {
		return nil, provider.ErrNotOnBestChain
	}

	return r.inner.GetBlock(h)
}

func TestBlockIndexer_FeeStatsBoundsRefuseValuesThatWouldWrap(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)

	for name, set := range map[string]func(*indexer.BlockIndexerConfig){
		"lookback max int64":  func(c *indexer.BlockIndexerConfig) { c.FeeStatsLookback = 1<<63 - 1 },
		"lookback wraps":      func(c *indexer.BlockIndexerConfig) { c.FeeStatsLookback = 1<<63 + 5 },
		"retention wraps":     func(c *indexer.BlockIndexerConfig) { c.FeeStatsRetention = 1<<64 - 1 },
		"lookback above max":  func(c *indexer.BlockIndexerConfig) { c.FeeStatsLookback = indexer.MaxFeeStatsBlocks + 1 },
		"retention above max": func(c *indexer.BlockIndexerConfig) { c.FeeStatsRetention = indexer.MaxFeeStatsBlocks + 1 },
	} {
		cfg := testConfig(addr)
		set(&cfg)

		_, err := indexer.NewBlockIndexer(cfg, openDB(t, dbPath(t)), nil, nil)
		require.ErrorIs(t, err, indexer.ErrInvalidConfig, name)
	}

	cfg := testConfig(addr)
	cfg.FeeStatsLookback, cfg.FeeStatsRetention = indexer.MaxFeeStatsBlocks, indexer.MaxFeeStatsBlocks

	_, err := indexer.NewBlockIndexer(cfg, openDB(t, dbPath(t)), nil, nil)
	require.NoError(t, err, "the maximum itself is accepted")
}

func TestRetryWaitGrowsThenStaysAtTheCap(t *testing.T) {
	t.Parallel()

	want := map[int]uint64{1: 1, 2: 1, 3: 2, 4: 4, 5: 8, 6: 16, 7: 16, 8: 16, 40: 16, 64: 16, 65: 16, 66: 16, 67: 16, 1000: 16,
		1<<31 - 1: 16}

	for fails, wait := range want {
		require.Equal(t, wait, indexer.RetryWait(fails), "after %d failures", fails)
	}

	require.Equal(t, uint64(16), indexer.RetryWait(int(^uint(0)>>1)), "the largest int")
}

// The syncer knows the node's tip after a pass that finds it already there, so the lookback gate
// works at once after a restart.
func TestBlockSyncer_NodeTipHeightIsKnownAfterANoOpSync(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)
	chain := newFakeChain(t)
	mineFees(t, chain, 1000, 1100, 1200)

	cfg := testConfig(addr)
	cfg.ConfirmationBlockCount = 1

	path := dbPath(t)
	h := start(t, chain, cfg, path)
	waitConfirmed(t, h.db, 3)
	h.stop()

	h2 := start(t, chain, cfg, path) // Reset returns the node's tip: nothing to roll forward

	require.Eventually(t, func() bool { return h2.syncer.NodeTipHeight() == 3 }, 10*time.Second, time.Millisecond)
}

// A head block whose fetch failed is retried while the chain is idle: the tip block must not stay
// without statistics until the next block arrives.
func TestHeadView_MissingStatsOfTheTipAreRetriedWhileTheChainIsIdle(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)
	chain := newFakeChain(t)
	mineFees(t, chain, 1000, 1100, 1200, 1300, 1400, 1500) // 1..6, then no more blocks

	wrapped := &headFailureChain{fakeChain: chain, err: provider.ErrNotOnBestChain, calls: map[indexer.Hash]int{}}
	h := start(t, wrapped, testConfig(addr), dbPath(t))

	require.Eventually(t, func() bool {
		stats, err := h.db.GetFeeStats(6)

		return err == nil && stats.P75() == rateOf(1500)
	}, 10*time.Second, 5*time.Millisecond, "the tip row appears with no new block")

	requireNoFatal(t, h)

	tip, err := h.db.GetFeeTip()
	require.NoError(t, err)
	require.EqualValues(t, 6, tip.Height)
}

// The idle retry follows the same backoff as the roll-forward retry: a block that keeps failing is
// not fetched on every pass.
func TestHeadView_IdleRetryBacksOff(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)
	chain := newFakeChain(t)
	mineFees(t, chain, 1000, 1100, 1200, 1300, 1400, 1500, 1600, 1700) // 1..8

	cfg := testConfig(addr)
	cfg.ConfirmationBlockCount = 4

	d := drive(t, chain, cfg)
	d.forward(t, 0, 2)

	tipHash := d.header(t, 3).Hash
	calls := 0
	failing := map[indexer.Hash]bool{tipHash: true}
	counting := idleCountingRetriever{selectiveRetriever{retrieverOf(chain), failing}, &calls}

	require.NoError(t, d.idx.RollForward(d.header(t, 3), counting))

	base := calls

	for range 40 {
		d.idx.RetryMissing(counting)
	}

	// Waits of 1, 1, 2, 4, 8, 16 passes: far fewer than one fetch per pass.
	require.Greater(t, calls, base)
	require.Less(t, calls-base, 10)

	delete(failing, tipHash)

	for range 20 {
		d.idx.RetryMissing(counting)
	}

	require.Equal(t, rateOf(1200), feeStatsAt(t, d.fee, 3).P75())
}

type idleCountingRetriever struct {
	selectiveRetriever
	calls *int
}

func (r idleCountingRetriever) GetBlock(h indexer.BlockHeader) (*provider.Block, error) {
	*r.calls++

	return r.selectiveRetriever.GetBlock(h)
}
