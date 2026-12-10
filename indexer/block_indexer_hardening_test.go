package indexer_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
)

// A consumer reads the outbox, a deep reorg removes some of what it read, then it reports back.
// The batch must not fail, and what it acted on must not be offered again when it confirms again.
func TestBlockIndexer_MarkProcessedAfterADeepRevertDoesNotCreditTwice(t *testing.T) {
	t.Parallel()

	addr, script := testAddress(t, 1)
	chain := newFakeChain(t)

	depA, _ := deposit(t, script, 10_000)
	depB, _ := deposit(t, script, 20_000)
	depC, _ := deposit(t, script, 30_000)

	chain.mine(t)       // 1
	chain.mine(t, depA) // 2: stays
	chain.mine(t)       // 3
	chain.mine(t, depB) // 4: replaced, comes back
	chain.mine(t, depC) // 5: replaced, gone

	for range 4 {
		chain.mine(t) // 6..9
	}

	cfg := testConfig(addr)
	cfg.DeepReorgPolicy = indexer.DeepReorgRevert

	h := start(t, chain, cfg, dbPath(t))
	waitConfirmed(t, h.db, 7)

	batch, err := h.db.GetUnprocessedConfirmedTxs(0)
	require.NoError(t, err)
	require.Len(t, batch, 3)

	// Blocks 4..9 are replaced by 4..10; depB is mined again in the last one, which stays unconfirmed.
	newTxs := make([][]provider.BlockTx, 7)
	newTxs[6] = []provider.BlockTx{depB}

	chain.reorg(t, 6, newTxs...)
	waitConfirmed(t, h.db, 8)

	require.NoError(t, h.db.MarkConfirmedTxsProcessed(batch), "a reverted tx must not fail the batch")

	// depA, which stayed, is processed too.
	outbox, err := h.db.GetUnprocessedConfirmedTxs(0)
	require.NoError(t, err)
	require.Empty(t, outbox)

	// depB confirms again: it was acted on already.
	chain.mine(t)
	chain.mine(t)
	waitConfirmed(t, h.db, 10)
	requireNoFatal(t, h)

	stored, err := h.db.GetTx(depB.Txid)
	require.NoError(t, err)
	require.EqualValues(t, 10, stored.Height)

	require.Empty(t, outboxTxids(t, h.db), "credited exactly once")

	reverted, err := h.db.GetRevertedTxs()
	require.NoError(t, err)
	require.Len(t, reverted, 1, "depB's record is cleared when it confirms again")
	require.Equal(t, depC.Txid, reverted[0].TxID)
	require.True(t, reverted[0].Processed)
}

// Which transactions spend our outputs is decided from our own UTXO set; what the node says the
// prevout script was does not count.
func TestBlockIndexer_SpendsDoNotDependOnReportedPrevoutScripts(t *testing.T) {
	t.Parallel()

	addr, script := testAddress(t, 1)
	_, foreign := testAddress(t, 2)
	chain := newFakeChain(t)

	dep, depCoin := deposit(t, script, 50_000)

	// The node reports a foreign script for the prevout of the spend of our deposit...
	lying := coin{outpoint: depCoin.outpoint, out: wire.NewTxOut(50_000, foreign)}
	spend, _ := payTx(t, []coin{lying}, wire.NewTxOut(40_000, foreign))

	chain.mine(t)
	chain.mine(t, dep)
	chain.mine(t, spend)

	for range 3 {
		chain.mine(t)
	}

	h := start(t, chain, testConfig(addr), dbPath(t))
	waitConfirmed(t, h.db, 4)

	require.Empty(t, utxoOutpoints(t, h.db, 3), "the deposit is spent, whatever the reported script")
	require.Equal(t, []indexer.Outpoint{{TxID: depCoin.outpoint.Hash, Vout: depCoin.outpoint.Index}},
		utxoOutpoints(t, h.db, 2))
	require.Equal(t, []indexer.Hash{dep.Txid, spend.Txid}, outboxTxids(t, h.db))
}

// A coin at an address of interest that the indexer never saw created (it predates the start
// height) must stop the indexer: the UTXO set would have a hole.
func TestBlockIndexer_CoinOfInterestBeforeTheStartHeightIsFatal(t *testing.T) {
	t.Parallel()

	addr, script := testAddress(t, 1)
	chain := newFakeChain(t)

	dep, depCoin := deposit(t, script, 50_000)
	spend, _ := payTx(t, []coin{depCoin}, wire.NewTxOut(40_000, script))

	chain.mine(t)
	chain.mine(t)
	chain.mine(t, dep) // 3: before the start height
	chain.mine(t)
	chain.mine(t)
	chain.mine(t, spend) // 6

	for range 3 {
		chain.mine(t)
	}

	cfg := testConfig(addr)
	cfg.StartHeight = 5

	h := start(t, chain, cfg, dbPath(t))

	select {
	case err := <-h.syncer.ErrorCh():
		require.ErrorIs(t, err, indexer.ErrBlockIndexerFatal)
		require.ErrorIs(t, err, indexer.ErrStartHeightTooHigh)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "a coin of interest before the start height was not detected")
	}

	// Block 5 was stored, the block that spends the old coin was not.
	point, err := h.db.GetLatestConfirmedPoint()
	require.NoError(t, err)
	require.EqualValues(t, 5, point.Height)
}

// A prevout script that claims to be ours for a coin of a transaction of the same block is fine.
func TestBlockIndexer_CoinCreatedInTheSameBlockIsNotAHole(t *testing.T) {
	t.Parallel()

	addr, script := testAddress(t, 1)
	chain := newFakeChain(t)

	dep, depCoin := deposit(t, script, 50_000)
	spend, _ := payTx(t, []coin{depCoin}, wire.NewTxOut(40_000, script))

	chain.mine(t)
	chain.mine(t, dep, spend)

	for range 3 {
		chain.mine(t)
	}

	h := start(t, chain, testConfig(addr), dbPath(t))
	waitConfirmed(t, h.db, 3)
	requireNoFatal(t, h)
}

func TestBlockIndexer_ConfirmationDepthBounds(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)
	db := openDB(t, dbPath(t))

	t.Cleanup(func() { _ = db.Close() })

	cfg := testConfig(addr)

	cfg.ConfirmationBlockCount = indexer.MaxConfirmationBlockCount + 1
	_, err := indexer.NewBlockIndexer(cfg, db, nil, nil)
	require.ErrorIs(t, err, indexer.ErrInvalidConfig)

	cfg.ConfirmationBlockCount = indexer.MaxConfirmationBlockCount
	_, err = indexer.NewBlockIndexer(cfg, db, nil, nil)
	require.NoError(t, err)
}

func TestBlockIndexer_MainnetNeedsSixConfirmationsUnlessOverridden(t *testing.T) {
	t.Parallel()

	mainnetAddr := "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4"

	for _, tt := range []struct {
		depth    uint
		override bool
		ok       bool
	}{{1, false, false}, {5, false, false}, {6, false, true}, {0, false, true}, {1, true, true}} {
		db := openDB(t, dbPath(t))

		_, err := indexer.NewBlockIndexer(indexer.BlockIndexerConfig{
			Network: common.NetworkMainnet, AddressesOfInterest: []string{mainnetAddr},
			ConfirmationBlockCount: tt.depth, AllowLowConfirmationsOnMainnet: tt.override,
		}, db, nil, nil)

		if tt.ok {
			require.NoError(t, err, "%+v", tt)
		} else {
			require.ErrorIs(t, err, indexer.ErrInvalidConfig, "%+v", tt)
		}

		require.NoError(t, db.Close())
	}
}

func TestBlockIndexer_DatabasePinsStartHeightDepthAndStartHash(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)
	path := dbPath(t)

	base := testConfig(addr)
	base.StartHeight = 5
	base.StartHash = indexer.Hash{7}.String()

	db := openDB(t, path)
	_, err := indexer.NewBlockIndexer(base, db, nil, nil)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	for name, mutate := range map[string]func(*indexer.BlockIndexerConfig){
		"start height": func(c *indexer.BlockIndexerConfig) { c.StartHeight = 6 },
		"depth":        func(c *indexer.BlockIndexerConfig) { c.ConfirmationBlockCount = 4 },
		"start hash":   func(c *indexer.BlockIndexerConfig) { c.StartHash = "" },
	} {
		cfg := base
		mutate(&cfg)

		db = openDB(t, path)
		_, err = indexer.NewBlockIndexer(cfg, db, nil, nil)
		require.ErrorIs(t, err, indexer.ErrStoreMismatch, name)
		require.NoError(t, db.Close())
	}

	db = openDB(t, path)

	t.Cleanup(func() { _ = db.Close() })

	_, err = indexer.NewBlockIndexer(base, db, nil, nil)
	require.NoError(t, err, "the same configuration opens")
}

func TestBlockIndexer_StartHashGuardsTheFirstBlock(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)
	chain := newFakeChain(t)

	for range 6 {
		chain.mine(t)
	}

	right, err := chain.GetBlockHash(t.Context(), 3)
	require.NoError(t, err)

	cfg := testConfig(addr)
	cfg.StartHeight = 3
	cfg.StartHash = right.String()

	h := start(t, chain, cfg, dbPath(t))
	waitConfirmed(t, h.db, 4)
	requireNoFatal(t, h)

	// A node on another chain at that height stops the indexer before it stores anything.
	cfg.StartHash = indexer.Hash{1, 2, 3}.String()

	wrong := start(t, chain, cfg, dbPath(t))

	select {
	case err := <-wrong.syncer.ErrorCh():
		require.ErrorIs(t, err, indexer.ErrBlockIndexerFatal)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "a wrong start hash did not stop the indexer")
	}

	point, err := wrong.db.GetLatestConfirmedPoint()
	require.NoError(t, err)
	require.Nil(t, point)

	cfg.StartHash = "xyz"
	_, err = indexer.NewBlockIndexer(cfg, openDB(t, dbPath(t)), nil, nil)
	require.ErrorIs(t, err, indexer.ErrInvalidConfig)
}

// The confirmed block handler may call back into the indexer.
func TestBlockIndexer_HandlerRunsOutsideTheLock(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)
	chain := newFakeChain(t)
	db := openDB(t, dbPath(t))

	t.Cleanup(func() { _ = db.Close() })

	cfg := testConfig(addr)
	cfg.ConfirmationBlockCount = 1

	var idx *indexer.BlockIndexer

	called := make(chan error, 1)

	idx, err := indexer.NewBlockIndexer(cfg, db, func(block *indexer.Block, _ []*indexer.Tx) error {
		called <- idx.RollBackward(block.Point()) // takes the indexer's lock

		return nil
	}, hclog.NewNullLogger())
	require.NoError(t, err)

	_, err = idx.Reset()
	require.NoError(t, err)

	genesis, err := chain.GetBlockHash(t.Context(), 0)
	require.NoError(t, err)

	go func() { _ = idx.RollForward(indexer.BlockHeader{Hash: genesis}, retrieverOf(chain)) }()

	select {
	case err := <-called:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the handler was called with the indexer's lock held")
	}
}

// nextPersistentAlert returns the next alert that is not about the fee statistics of a block (those
// have their own tests): the missing prevouts that fail these chains raise both kinds.
func nextPersistentAlert(t *testing.T, h *harness, wait time.Duration) error {
	t.Helper()

	deadline := time.After(wait)

	for {
		select {
		case err := <-h.syncer.AlertCh():
			if !errors.Is(err, indexer.ErrHeadFeeStatsUnavailable) {
				return err
			}
		case <-deadline:
			return nil
		}
	}
}

func expectAlert(t *testing.T, h *harness) {
	t.Helper()

	err := nextPersistentAlert(t, h, 10*time.Second)
	require.Error(t, err, "no escalation")
	require.ErrorIs(t, err, indexer.ErrPersistentPrevoutsUnavailable)
	require.ErrorIs(t, err, provider.ErrPrevoutsUnavailable)
	require.NotErrorIs(t, err, indexer.ErrBlockIndexerFatal, "an alert, not a stop")
}

func requireNoAlert(t *testing.T, h *harness) {
	t.Helper()

	if err := nextPersistentAlert(t, h, 20*time.Millisecond); err != nil {
		require.FailNow(t, "unexpected alert", "%v", err)
	}
}

func prevoutFailureChain(t *testing.T, flaky bool) *fakeChain {
	t.Helper()

	chain := newFakeChain(t)

	for range 4 {
		chain.mine(t)
	}

	chain.setMissingPrevouts(true)
	chain.setFlaky(flaky)

	return chain
}

func TestBlockSyncer_PersistentMissingPrevoutsIsAlertedOnAlertChOnly(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)
	chain := prevoutFailureChain(t, false)

	h := startCustom(t, chain, testConfig(addr),
		indexer.BlockSyncerConfig{PollInterval: 2 * time.Millisecond, PrevoutFailureThreshold: 3}, dbPath(t), nil, nil)

	expectAlert(t, h)

	// Once per streak; the syncer goes on and ErrorCh stays silent (it is for fatal errors).
	fetches := chain.blockFetches()

	require.Eventually(t, func() bool { return chain.blockFetches() > fetches+10 }, 10*time.Second, time.Millisecond)
	requireNoAlert(t, h)

	select {
	case err := <-h.syncer.ErrorCh():
		require.FailNow(t, "the alert reached ErrorCh", "%v", err)
	default:
	}

	// It recovers when the node can serve the prevouts, and a new streak alerts again.
	chain.setMissingPrevouts(false)
	waitConfirmed(t, h.db, 2) // tip 4

	chain.setMissingPrevouts(true)
	chain.mine(t)

	expectAlert(t, h)
}

func TestBlockSyncer_TransientErrorsDoNotHideAPersistentPrevoutProblem(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)
	chain := prevoutFailureChain(t, true) // every second pass fails for an unrelated reason

	h := startCustom(t, chain, testConfig(addr),
		indexer.BlockSyncerConfig{PollInterval: 2 * time.Millisecond, PrevoutFailureThreshold: 3}, dbPath(t), nil, nil)

	expectAlert(t, h)
}

func TestBlockSyncer_TriggersAreRateLimited(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)
	chain := newFakeChain(t)
	trigger := &manualTrigger{ch: make(chan struct{}, 1)}

	// The wait between trigger-started passes is replaced by one the test controls, so nothing
	// here depends on timing.
	waits := make(chan time.Duration, 4)
	release := make(chan struct{})

	db := openDB(t, dbPath(t))

	t.Cleanup(func() { _ = db.Close() })

	idx, err := indexer.NewBlockIndexer(testConfig(addr), db, nil, nil)
	require.NoError(t, err)

	const minInterval = time.Hour

	syncer := indexer.NewBlockSyncer(chain, idx,
		indexer.BlockSyncerConfig{PollInterval: time.Hour, MinTriggerInterval: minInterval}, trigger, nil)
	indexer.SetThrottle(syncer, func(ctx context.Context, d time.Duration) bool {
		waits <- d

		select {
		case <-release:
			return true
		case <-ctx.Done():
			return false
		}
	})

	require.NoError(t, syncer.Sync())
	t.Cleanup(func() { _ = syncer.Close() })

	require.Eventually(t, func() bool { return chain.bestHashCalls() == 1 }, 10*time.Second, time.Millisecond)

	trigger.ch <- struct{}{}

	// The syncer asks to wait for (nearly) the whole minimum interval...
	select {
	case d := <-waits:
		require.Positive(t, d)
		require.LessOrEqual(t, d, minInterval)
		require.Greater(t, d, minInterval-time.Minute)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "the trigger-started pass was not throttled")
	}

	// ... and while it waits no pass runs, however many triggers come: the syncer is blocked in
	// the wait, so this cannot depend on timing.
	require.Equal(t, 1, chain.bestHashCalls())

	// Once the wait is over the pass runs.
	close(release)
	require.Eventually(t, func() bool { return chain.bestHashCalls() == 2 }, 10*time.Second, time.Millisecond)
}

// Under DeepReorgRevert the replacement chain may spend our coin again, at another height: the
// coin is live again after the revert, so the claimed spend is no hole.
func TestBlockIndexer_DeepRevertThenReplacementChainSpendsOurCoin(t *testing.T) {
	t.Parallel()

	addr, script := testAddress(t, 1)
	_, foreign := testAddress(t, 2)
	chain := newFakeChain(t)

	dep, depCoin := deposit(t, script, 50_000)
	spend, _ := payTx(t, []coin{depCoin}, wire.NewTxOut(40_000, foreign))

	chain.mine(t)        // 1
	chain.mine(t, dep)   // 2
	chain.mine(t)        // 3
	chain.mine(t, spend) // 4

	for range 4 {
		chain.mine(t) // 5..8: confirmed 6
	}

	cfg := testConfig(addr)
	cfg.DeepReorgPolicy = indexer.DeepReorgRevert

	h := start(t, chain, cfg, dbPath(t))
	waitConfirmed(t, h.db, 6)

	// Blocks 3..8 are replaced by 3..9; the spend comes back at height 6.
	newTxs := make([][]provider.BlockTx, 4)
	newTxs[3] = []provider.BlockTx{spend}

	chain.reorg(t, 6, newTxs...)
	waitConfirmed(t, h.db, 7)
	requireNoFatal(t, h)

	stored, err := h.db.GetTx(spend.Txid)
	require.NoError(t, err)
	require.EqualValues(t, 6, stored.Height)

	coinOp := indexer.Outpoint{TxID: depCoin.outpoint.Hash, Vout: depCoin.outpoint.Index}
	require.Equal(t, []indexer.Outpoint{coinOp}, utxoOutpoints(t, h.db, 5))
	require.Empty(t, utxoOutpoints(t, h.db, 7))

	reverted, err := h.db.GetRevertedTxs()
	require.NoError(t, err)
	require.Empty(t, reverted)
}

func TestBlockSyncer_AlertChKeepsTheNewestAlertWhenNobodyReads(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)
	chain := prevoutFailureChain(t, false) // tip 4

	h := startCustom(t, chain, testConfig(addr),
		indexer.BlockSyncerConfig{PollInterval: 2 * time.Millisecond, PrevoutFailureThreshold: 2}, dbPath(t), nil, nil)

	// First streak, at block 0: an alert is queued and left unread.
	require.Eventually(t, func() bool { return len(h.syncer.AlertCh()) == 1 }, 10*time.Second, time.Millisecond)

	// The node recovers (the streak ends), then fails again for a later block.
	chain.setMissingPrevouts(false)
	waitConfirmed(t, h.db, 2)

	chain.setMissingPrevouts(true)
	chain.mine(t)

	// A second alert replaces the first: wait until enough failed passes have happened for it.
	fetches := chain.blockFetches()

	require.Eventually(t, func() bool { return chain.blockFetches() >= fetches+6 }, 10*time.Second, time.Millisecond)

	err := nextPersistentAlert(t, h, 10*time.Second)
	require.ErrorIs(t, err, indexer.ErrPersistentPrevoutsUnavailable)
	require.Contains(t, err.Error(), "(3, ", "the newest alert is about block 3")
	require.NotContains(t, err.Error(), "(0, ", "the oldest was dropped")

	require.Empty(t, h.syncer.AlertCh(), "only the newest alert was kept")
}
