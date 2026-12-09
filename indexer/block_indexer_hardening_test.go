package indexer_test

import (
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

	// ... and our script for the prevout of a spend of something that is not ours.
	other := freshCoin(9_000)
	other.out = wire.NewTxOut(9_000, script)
	notOurs, _ := payTx(t, []coin{other}, wire.NewTxOut(5_000, foreign))

	chain.mine(t)
	chain.mine(t, dep)
	chain.mine(t, spend, notOurs)

	for range 3 {
		chain.mine(t)
	}

	h := start(t, chain, testConfig(addr), dbPath(t))
	waitConfirmed(t, h.db, 4)

	require.Empty(t, utxoOutpoints(t, h.db, 3), "the deposit is spent, whatever the reported script")
	require.Equal(t, []indexer.Outpoint{{TxID: depCoin.outpoint.Hash, Vout: depCoin.outpoint.Index}},
		utxoOutpoints(t, h.db, 2))
	require.Equal(t, []indexer.Hash{dep.Txid, spend.Txid}, outboxTxids(t, h.db), "the second spend is not ours")

	_, err := h.db.GetTx(notOurs.Txid)
	require.ErrorIs(t, err, indexer.ErrNotFound)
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

func TestBlockSyncer_PersistentMissingPrevoutsIsEscalatedOnce(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)
	chain := newFakeChain(t)

	for range 4 {
		chain.mine(t)
	}

	chain.setMissingPrevouts(true)

	h := startCustom(t, chain, testConfig(addr),
		indexer.BlockSyncerConfig{PollInterval: 2 * time.Millisecond, PrevoutFailureThreshold: 3}, dbPath(t), nil, nil)

	select {
	case err := <-h.syncer.ErrorCh():
		require.ErrorIs(t, err, indexer.ErrPersistentPrevoutsUnavailable)
		require.ErrorIs(t, err, provider.ErrPrevoutsUnavailable)
		require.NotErrorIs(t, err, indexer.ErrBlockIndexerFatal, "an alert, not a stop")
	case <-time.After(10 * time.Second):
		require.FailNow(t, "no escalation")
	}

	// Once per streak, and the syncer goes on: it recovers when the node can serve the prevouts.
	time.Sleep(50 * time.Millisecond)

	select {
	case err := <-h.syncer.ErrorCh():
		require.FailNow(t, "escalated again", "%v", err)
	default:
	}

	chain.setMissingPrevouts(false)
	waitConfirmed(t, h.db, 2) // tip 4
}

func TestBlockSyncer_TriggersAreRateLimited(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)
	chain := newFakeChain(t)
	trigger := &manualTrigger{ch: make(chan struct{}, 1)}

	_ = startCustom(t, chain, testConfig(addr),
		indexer.BlockSyncerConfig{PollInterval: time.Hour, MinTriggerInterval: 400 * time.Millisecond}, dbPath(t), nil, trigger)

	require.Eventually(t, func() bool { return chain.bestHashCalls() == 1 }, 5*time.Second, time.Millisecond)

	// A burst of triggers right after the first pass: only one more pass, and not before the interval.
	for range 3 {
		select {
		case trigger.ch <- struct{}{}:
		default:
		}

		time.Sleep(5 * time.Millisecond)
	}

	time.Sleep(100 * time.Millisecond)
	require.Equal(t, 1, chain.bestHashCalls(), "a trigger must not start a pass within the minimum interval")

	require.Eventually(t, func() bool { return chain.bestHashCalls() >= 2 }, 5*time.Second, 5*time.Millisecond)
}
