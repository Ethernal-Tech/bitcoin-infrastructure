package indexer_test

import (
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
)

// scriptedChain builds a chain of height 29 with deposits to script and some spends, and returns
// it with the txids of those transactions.
func scriptedChain(t *testing.T, script, other []byte) *fakeChain {
	t.Helper()

	chain := newFakeChain(t)

	var coins []coin

	for height := 1; height < 30; height++ {
		var txs []provider.BlockTx

		switch {
		case height%7 == 0: // a deposit
			dep, c := deposit(t, script, int64(10_000*height))
			txs = append(txs, dep)
			coins = append(coins, c)
		case height%11 == 0 && len(coins) > 0 && coins[len(coins)-1].out.Value > 5_000: // a spend of the newest coin
			last := len(coins) - 1
			spend, created := payTx(t, coins[last:], wire.NewTxOut(coins[last].out.Value-2_000, other),
				wire.NewTxOut(500, script))
			txs = append(txs, spend)
			coins[last] = created[1]
		}

		chain.mine(t, txs...)
	}

	return chain
}

// requireSameView checks that two stores hold the same confirmed view for the heights from..to:
// blocks, UTXO sets and transactions, compared as stored JSON.
func requireSameView(t *testing.T, a, b indexer.StorageHandler, from, to int64) {
	t.Helper()

	for height := from; height <= to; height++ {
		blockA, err := a.GetConfirmedBlockByHeight(height)
		require.NoError(t, err)

		blockB, err := b.GetConfirmedBlockByHeight(height)
		require.NoError(t, err)
		require.JSONEq(t, mustJSON(t, blockA), mustJSON(t, blockB), "block %d", height)

		utxosA, err := a.GetUTXOs(height)
		require.NoError(t, err)

		utxosB, err := b.GetUTXOs(height)
		require.NoError(t, err)
		require.Equal(t, mustJSON(t, utxosA), mustJSON(t, utxosB), "UTXO set as of %d", height)

		for _, txid := range blockA.TxIDs {
			txA, err := a.GetTx(txid)
			require.NoError(t, err)

			txB, err := b.GetTx(txid)
			require.NoError(t, err)
			require.Equal(t, mustJSON(t, txA), mustJSON(t, txB), "tx %s", txid)
		}
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()

	raw, err := json.Marshal(v)
	require.NoError(t, err)

	return string(raw)
}

// stopAfter delivers the first limit blocks to the handler and then fails every call: the
// syncer sits in its retry loop, as after a crash, while the stored state stays where it was.
type stopAfter struct {
	indexer.BlockSyncerHandler

	limit int
	count atomic.Int64
}

func (s *stopAfter) RollForward(header indexer.BlockHeader, r indexer.BlockRetriever) error {
	if s.count.Add(1) > int64(s.limit) {
		return errors.New("simulated crash")
	}

	return s.BlockSyncerHandler.RollForward(header, r)
}

func TestBlockSyncer_RestartInTheMiddleOfASync(t *testing.T) {
	t.Parallel()

	addr, script := testAddress(t, 1)
	_, other := testAddress(t, 2)
	chain := scriptedChain(t, script, other)
	cfg := testConfig(addr)
	last := chain.tipHeight() - int64(cfg.ConfirmationBlockCount) + 1

	// Reference: one uninterrupted run.
	ref := start(t, chain, cfg, dbPath(t))
	waitConfirmed(t, ref.db, last)

	// The interrupted run: it processes 12 blocks and then stops being able to.
	path := dbPath(t)

	var crashing *stopAfter

	first := startWith(t, chain, cfg, path, func(h indexer.BlockSyncerHandler) indexer.BlockSyncerHandler {
		crashing = &stopAfter{BlockSyncerHandler: h, limit: 12}

		return crashing
	}, nil)

	require.Eventually(t, func() bool { return crashing.count.Load() > 12 }, 10*time.Second, 5*time.Millisecond)

	midway, err := first.db.GetLatestConfirmedPoint()
	require.NoError(t, err)
	require.NotNil(t, midway)
	require.Less(t, midway.Height, last, "the run must have been cut short")

	first.stop()

	// Restart on the same file: it resumes after the latest confirmed block and ends in the same state.
	second := start(t, chain, cfg, path)
	waitConfirmed(t, second.db, last)

	requireSameView(t, ref.db, second.db, 0, last)
	require.Equal(t, outboxTxids(t, ref.db), outboxTxids(t, second.db))
	requireNoFatal(t, second)
}

func TestBlockSyncer_IndexersStartedAtDifferentHeightsAgree(t *testing.T) {
	t.Parallel()

	addr, script := testAddress(t, 1)
	_, other := testAddress(t, 2)
	chain := scriptedChain(t, script, other) // first deposit at height 7

	cfgA := testConfig(addr)

	cfgB := testConfig(addr)
	cfgB.StartHeight = 5 // after genesis, before the first deposit

	last := chain.tipHeight() - int64(cfgA.ConfirmationBlockCount) + 1

	a := start(t, chain, cfgA, dbPath(t))
	b := start(t, chain, cfgB, dbPath(t))

	waitConfirmed(t, a.db, last)
	waitConfirmed(t, b.db, last)

	requireSameView(t, a.db, b.db, 5, last)

	// The later indexer knows nothing about what came before its first block.
	_, err := b.db.GetUTXOs(4)
	require.ErrorIs(t, err, indexer.ErrHeightNotIndexed)

	_, err = b.db.GetConfirmedBlockByHeight(4)
	require.ErrorIs(t, err, indexer.ErrNotFound)

	// And the outbox of B is the outbox of A (nothing relevant happened before height 5).
	require.Equal(t, outboxTxids(t, a.db), outboxTxids(t, b.db))
	require.NotEmpty(t, utxoOutpoints(t, a.db, last))
}

func TestBlockSyncer_StartHeightBeyondTheTipWaits(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)
	chain := newFakeChain(t)

	cfg := testConfig(addr)
	cfg.StartHeight = 4

	h := start(t, chain, cfg, dbPath(t))

	for range 8 {
		chain.mine(t)
	}

	// Blocks 4.. are indexed; tip 8, confirmed 6.
	waitConfirmed(t, h.db, 6)

	first, err := h.db.GetConfirmedBlockByHeight(4)
	require.NoError(t, err)

	parent, err := chain.GetBlockHash(t.Context(), 3)
	require.NoError(t, err)
	require.Equal(t, parent, first.PrevHash)
}

func TestBlockSyncer_LaggingNodeIsNotAReorg(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)
	chain := newFakeChain(t)

	for range 10 {
		chain.mine(t)
	}

	h := start(t, chain, testConfig(addr), dbPath(t))
	waitConfirmed(t, h.db, 8)

	// The endpoint switches to a backend that has not seen the newest blocks yet.
	chain.hide(5)
	time.Sleep(100 * time.Millisecond)
	requireNoFatal(t, h)

	point, err := h.db.GetLatestConfirmedPoint()
	require.NoError(t, err)
	require.EqualValues(t, 8, point.Height, "a lagging node must not roll the confirmed view back")

	chain.hide(-1)
	chain.mine(t)
	waitConfirmed(t, h.db, 9)
	requireNoFatal(t, h)
}

func TestBlockSyncer_ChainShorterThanOursIsAReorg(t *testing.T) {
	t.Parallel()

	// A node whose best chain is a prefix of what we followed: the unconfirmed blocks are rolled back.
	addr, _ := testAddress(t, 1)
	chain := newFakeChain(t)

	for range 10 {
		chain.mine(t)
	}

	h := start(t, chain, testConfig(addr), dbPath(t))
	waitConfirmed(t, h.db, 8)

	chain.mu.Lock()
	chain.best = chain.best[:10] // tip 9: the blocks 10 is not on the best chain any more
	chain.mu.Unlock()

	time.Sleep(100 * time.Millisecond)
	requireNoFatal(t, h)

	chain.mine(t) // a new block 10
	chain.mine(t)
	waitConfirmed(t, h.db, 9)
	requireNoFatal(t, h)
}

type manualTrigger struct{ ch chan struct{} }

func (m *manualTrigger) Notifications() <-chan struct{} { return m.ch }
func (m *manualTrigger) Close() error                   { return nil }

func TestBlockSyncer_TriggerCutsThePollWaitShort(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)
	chain := newFakeChain(t)
	trigger := &manualTrigger{ch: make(chan struct{}, 1)}

	db := openDB(t, dbPath(t))

	t.Cleanup(func() { _ = db.Close() })

	cfg := testConfig(addr)
	cfg.ConfirmationBlockCount = 1

	idx, err := indexer.NewBlockIndexer(cfg, db, nil, hclog.NewNullLogger())
	require.NoError(t, err)

	// A poll every hour: only the trigger can make the syncer look again.
	syncer := indexer.NewBlockSyncer(chain, idx, indexer.BlockSyncerConfig{PollInterval: time.Hour}, trigger, nil)
	require.NoError(t, syncer.Sync())
	t.Cleanup(func() { _ = syncer.Close() })

	waitConfirmed(t, db, 0) // the first pass runs at once

	chain.mine(t)
	chain.mine(t)

	time.Sleep(50 * time.Millisecond)

	point, err := db.GetLatestConfirmedPoint()
	require.NoError(t, err)
	require.EqualValues(t, 0, point.Height, "without a trigger nothing happens before the next poll")

	trigger.ch <- struct{}{}

	waitConfirmed(t, db, 2)
}

func TestBlockSyncer_CloseStopsTheSyncer(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)
	chain := newFakeChain(t)
	h := start(t, chain, testConfig(addr), dbPath(t))

	require.NoError(t, h.syncer.Close())
	require.NoError(t, h.syncer.Close(), "closing twice is fine")

	fetches := chain.blockFetches()

	for range 10 {
		chain.mine(t)
	}

	time.Sleep(50 * time.Millisecond)
	require.Equal(t, fetches, chain.blockFetches())
}
