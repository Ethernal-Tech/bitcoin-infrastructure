package indexer_test

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
)

// anchorStub is a handler that starts above genesis (anchor at height 2) and records what the
// syncer tells it.
type anchorStub struct {
	mu        sync.Mutex
	forward   []indexer.BlockPoint
	backward  []indexer.BlockPoint
	anchorSet bool
}

func (a *anchorStub) Reset() (indexer.BlockPoint, error) { return indexer.BlockPoint{Height: 2}, nil }

func (a *anchorStub) RollForward(h indexer.BlockHeader, _ indexer.BlockRetriever) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.forward = append(a.forward, h.Point())

	return nil
}

func (a *anchorStub) RollBackward(p indexer.BlockPoint) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.backward = append(a.backward, p)

	return nil
}

func (a *anchorStub) snapshot() (forward, backward []indexer.BlockPoint) {
	a.mu.Lock()
	defer a.mu.Unlock()

	return append([]indexer.BlockPoint(nil), a.forward...), append([]indexer.BlockPoint(nil), a.backward...)
}

// anchoredStub adds AnchorHeight to the stub.
type anchoredStub struct{ *anchorStub }

func (anchoredStub) AnchorHeight() int64 { return 2 }

func runStub(t *testing.T, handler indexer.BlockSyncerHandler, stub *anchorStub) *fakeChain {
	t.Helper()

	chain := newFakeChain(t)

	for range 4 {
		chain.mine(t) // tip 4
	}

	syncer := indexer.NewBlockSyncer(chain, handler,
		indexer.BlockSyncerConfig{PollInterval: testPollInterval}, nil, nil)
	require.NoError(t, syncer.Sync())
	t.Cleanup(func() { _ = syncer.Close() })

	require.Eventually(t, func() bool {
		forward, _ := stub.snapshot()

		return len(forward) == 2 // blocks 3 and 4
	}, 10*time.Second, time.Millisecond)

	// Blocks 2..4 are replaced by 2..5: the common ancestor is at height 1, below the anchor.
	chain.reorg(t, 3)

	return chain
}

func TestBlockSyncer_NeverWalksBelowTheAnchorOfAnAnchoredHandler(t *testing.T) {
	t.Parallel()

	stub := &anchorStub{}
	chain := runStub(t, anchoredStub{stub}, stub)

	newAnchor, err := chain.GetBlockHash(t.Context(), 2)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		forward, _ := stub.snapshot()

		return len(forward) == 5 // 3, 4, then 3, 4, 5 of the new chain
	}, 10*time.Second, time.Millisecond)

	_, backward := stub.snapshot()
	require.Equal(t, []indexer.BlockPoint{{Height: 2, Hash: newAnchor}}, backward,
		"the new best-chain block at the anchor height is the ancestor, never one below it")
}

func TestBlockSyncer_HandlerWithoutAnchorIsFollowedDownToTheCommonAncestor(t *testing.T) {
	t.Parallel()

	stub := &anchorStub{}
	chain := runStub(t, stub, stub) // no AnchorHeight method

	common, err := chain.GetBlockHash(t.Context(), 1)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		_, backward := stub.snapshot()

		return len(backward) == 1
	}, 10*time.Second, time.Millisecond)

	_, backward := stub.snapshot()
	require.Equal(t, []indexer.BlockPoint{{Height: 1, Hash: common}}, backward, "unchanged behaviour")
}

// The reorg of the reviewer's repro: StartHeight 3, nothing confirmed yet, the new chain's common
// ancestor with the old one is at height 1.
func TestBlockIndexer_ReorgBelowTheStartHeightBeforeAnyConfirmationReAnchors(t *testing.T) {
	t.Parallel()

	addr, script := testAddress(t, 1)
	chain := newFakeChain(t)

	oldDep, _ := deposit(t, script, 11_000)
	newDep, _ := deposit(t, script, 22_000)

	chain.mine(t)
	chain.mine(t)
	chain.mine(t, oldDep) // 3: only on the old chain
	chain.mine(t)         // 4

	cfg := testConfig(addr)
	cfg.StartHeight = 3

	h := start(t, chain, cfg, dbPath(t))

	// Blocks 3 and 4 are fetched once each, as head blocks for their fee statistics.
	require.Eventually(t, func() bool { return chain.blockFetches() == 2 && chain.bestHashCalls() >= 2 },
		10*time.Second, time.Millisecond)

	// Blocks 2..4 are replaced by 2..5; the deposit is on the new chain at height 4.
	newTxs := [][]provider.BlockTx{nil, nil, {newDep}}
	chain.reorg(t, 3, newTxs...)

	for range 3 {
		chain.mine(t) // tip 8: block 3 (depth 3) and 4, 5, 6 confirmed
	}

	waitConfirmed(t, h.db, 6)
	requireNoFatal(t, h)

	for height := int64(3); height <= 6; height++ {
		want, err := chain.GetBlockHash(t.Context(), height)
		require.NoError(t, err)

		got, err := h.db.GetBlockHash(height)
		require.NoError(t, err)
		require.Equal(t, want, got, "only blocks of the new chain are stored, height %d", height)
	}

	require.Equal(t, []indexer.Hash{newDep.Txid}, outboxTxids(t, h.db))
	require.Len(t, utxoOutpoints(t, h.db, 6), 1)

	_, err := h.db.GetTx(oldDep.Txid)
	require.ErrorIs(t, err, indexer.ErrNotFound)
}

// Blocks are confirmed already when the anchor itself is replaced: a deep reorg.
func TestBlockIndexer_ReorgOfTheAnchorAfterConfirmations(t *testing.T) {
	t.Parallel()

	for _, policy := range []indexer.DeepReorgPolicy{indexer.DeepReorgFatal, indexer.DeepReorgRevert} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()

			addr, script := testAddress(t, 1)
			chain := newFakeChain(t)

			onlyOld, _ := deposit(t, script, 11_000)
			onBoth, _ := deposit(t, script, 22_000)
			onlyNew, _ := deposit(t, script, 33_000)

			chain.mine(t)
			chain.mine(t)
			chain.mine(t, onlyOld) // 3
			chain.mine(t, onBoth)  // 4

			for range 4 {
				chain.mine(t) // tip 8: confirmed up to 6
			}

			cfg := testConfig(addr)
			cfg.StartHeight = 3
			cfg.DeepReorgPolicy = policy

			h := start(t, chain, cfg, dbPath(t))
			waitConfirmed(t, h.db, 6)

			// The consumer has acted on the deposit that both chains contain.
			stored, err := h.db.GetTx(onBoth.Txid)
			require.NoError(t, err)
			require.NoError(t, h.db.MarkConfirmedTxsProcessed([]*indexer.Tx{stored}))

			// Blocks 2..8 are replaced by 2..9 (the anchor included): onBoth moves to height 4 (same height, another block).
			newTxs := [][]provider.BlockTx{nil, nil, {onBoth}, {onlyNew}}
			chain.reorg(t, 7, newTxs...)

			if policy == indexer.DeepReorgFatal {
				select {
				case err := <-h.syncer.ErrorCh():
					require.ErrorIs(t, err, indexer.ErrBlockIndexerFatal)
					require.ErrorIs(t, err, indexer.ErrDeepReorg)
				case <-time.After(10 * time.Second):
					require.FailNow(t, "replacing the anchor of a confirmed view must be a deep reorg")
				}

				return
			}

			chain.mine(t)
			chain.mine(t)
			waitConfirmed(t, h.db, 9) // tip 11: all of the new chain from 3 on
			requireNoFatal(t, h)

			for height := int64(3); height <= 9; height++ {
				want, err := chain.GetBlockHash(t.Context(), height)
				require.NoError(t, err)

				got, err := h.db.GetBlockHash(height)
				require.NoError(t, err)
				require.Equal(t, want, got, "height %d", height)
			}

			// Only the new chain's transactions remain; the one on both chains was not offered again.
			require.Equal(t, []indexer.Hash{onlyNew.Txid}, outboxTxids(t, h.db))

			_, err = h.db.GetTx(onlyOld.Txid)
			require.ErrorIs(t, err, indexer.ErrNotFound)

			moved, err := h.db.GetTx(onBoth.Txid)
			require.NoError(t, err)
			require.EqualValues(t, 4, moved.Height)
			require.Len(t, utxoOutpoints(t, h.db, 9), 2)
		})
	}
}

// With a pinned start hash, replacing the anchor replaces the pinned block: the indexer stops
// before it reverts anything, under either policy.
func TestBlockIndexer_PinnedStartHashMakesAnAnchorReorgFatalBeforeAnyRevert(t *testing.T) {
	t.Parallel()

	for _, policy := range []indexer.DeepReorgPolicy{indexer.DeepReorgFatal, indexer.DeepReorgRevert} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()

			addr, script := testAddress(t, 1)
			chain := newFakeChain(t)
			dep, _ := deposit(t, script, 11_000)

			chain.mine(t)
			chain.mine(t)
			chain.mine(t, dep) // 3

			for range 5 {
				chain.mine(t) // tip 8: confirmed up to 6
			}

			pin, err := chain.GetBlockHash(t.Context(), 3)
			require.NoError(t, err)

			cfg := testConfig(addr)
			cfg.StartHeight = 3
			cfg.StartHash = pin.String()
			cfg.DeepReorgPolicy = policy

			h := start(t, chain, cfg, dbPath(t))
			waitConfirmed(t, h.db, 6)

			chain.reorg(t, 7) // the anchor (2) and everything above it is replaced

			select {
			case err := <-h.syncer.ErrorCh():
				require.ErrorIs(t, err, indexer.ErrBlockIndexerFatal)
				require.Contains(t, err.Error(), "start hash")
			case <-time.After(10 * time.Second):
				require.FailNow(t, "replacing the anchor of a pinned start did not stop the indexer")
			}

			// Nothing was reverted.
			point, err := h.db.GetLatestConfirmedPoint()
			require.NoError(t, err)
			require.EqualValues(t, 6, point.Height)
			require.Equal(t, []indexer.Hash{dep.Txid}, outboxTxids(t, h.db))
			require.Len(t, utxoOutpoints(t, h.db, 6), 1)
		})
	}
}

// Nothing is confirmed yet and the pinned block is replaced: no re-anchoring, a fatal error.
func TestBlockIndexer_PinnedStartHashMakesAReAnchorFatal(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)
	chain := newFakeChain(t)

	for range 4 {
		chain.mine(t)
	}

	pin, err := chain.GetBlockHash(t.Context(), 3)
	require.NoError(t, err)

	cfg := testConfig(addr)
	cfg.StartHeight = 3
	cfg.StartHash = pin.String()

	db := openDB(t, dbPath(t))

	t.Cleanup(func() { _ = db.Close() })

	idx, err := indexer.NewBlockIndexer(cfg, db, nil, nil)
	require.NoError(t, err)

	_, err = idx.Reset()
	require.NoError(t, err)

	anchor, err := chain.GetBlockHash(t.Context(), 2)
	require.NoError(t, err)

	// The anchor's hash becomes known, then the chain replaces it.
	require.NoError(t, idx.RollBackward(indexer.BlockPoint{Height: 2, Hash: anchor}))

	err = idx.RollBackward(indexer.BlockPoint{Height: 2, Hash: indexer.Hash{9}})
	require.ErrorIs(t, err, indexer.ErrBlockIndexerFatal)
	require.Contains(t, err.Error(), "start hash")

	// Without a pin the same call re-anchors (see TestBlockIndexer_RepeatedAnchorReorgsBeforeAnyConfirmation).
}

func headerAt(t *testing.T, chain *fakeChain, height int64) indexer.BlockHeader {
	t.Helper()

	hash, err := chain.GetBlockHash(t.Context(), height)
	require.NoError(t, err)

	header, err := chain.GetBlockHeader(t.Context(), hash)
	require.NoError(t, err)
	require.NotNil(t, header.PrevHash)

	return indexer.BlockHeader{Height: height, Hash: hash, PrevHash: *header.PrevHash, Time: header.Time}
}

func newDirectIndexer(t *testing.T, startHeight int64) (*indexer.BlockIndexer, indexer.Database, string) {
	t.Helper()

	addr, _ := testAddress(t, 1)
	db := openDB(t, dbPath(t))

	t.Cleanup(func() { _ = db.Close() })

	cfg := testConfig(addr)
	cfg.StartHeight = startHeight

	idx, err := indexer.NewBlockIndexer(cfg, db, nil, nil)
	require.NoError(t, err)

	_, err = idx.Reset()
	require.NoError(t, err)

	return idx, db, addr
}

// The anchor is replaced twice before anything is confirmed (X, X', X”): the indexer keeps
// running and confirms the final chain only.
func TestBlockIndexer_RepeatedAnchorReorgsBeforeAnyConfirmation(t *testing.T) {
	t.Parallel()

	chain := newFakeChain(t)

	for range 4 {
		chain.mine(t)
	}

	idx, db, _ := newDirectIndexer(t, 3) // anchor 2, depth 3
	retriever := retrieverOf(chain)

	require.NoError(t, idx.RollForward(headerAt(t, chain, 3), retriever))
	require.NoError(t, idx.RollForward(headerAt(t, chain, 4), retriever))

	for round := range 2 { // X -> X', then X' -> X'': the second one is the re-anchor path
		chain.reorg(t, int(chain.tipHeight())-1) // everything above height 1 is replaced, one block longer

		require.NoError(t, idx.RollBackward(indexer.BlockPoint{Height: 2, Hash: headerAt(t, chain, 2).Hash}),
			"round %d", round)

		// Only two blocks of the new chain are delivered, so nothing is confirmed yet (depth 3).
		for height := int64(3); height <= 4; height++ {
			require.NoError(t, idx.RollForward(headerAt(t, chain, height), retriever), "round %d height %d", round, height)
		}
	}

	// The rest of the final chain, and more blocks, confirm its first blocks.
	for chain.tipHeight() < 9 {
		chain.mine(t)
	}

	for height := int64(5); height <= chain.tipHeight(); height++ {
		require.NoError(t, idx.RollForward(headerAt(t, chain, height), retriever))
	}

	point, err := db.GetLatestConfirmedPoint()
	require.NoError(t, err)
	require.NotNil(t, point)

	for height := int64(3); height <= point.Height; height++ {
		want, err := chain.GetBlockHash(t.Context(), height)
		require.NoError(t, err)

		got, err := db.GetBlockHash(height)
		require.NoError(t, err)
		require.Equal(t, want, got, "only blocks of the final chain, height %d", height)
	}
}

// A roll back to the anchor point whose hash the indexer knows is a no-op that drops the queue;
// to an anchor whose hash it does not know yet it fills the hash in, so the next block's parent
// is checked.
func TestBlockIndexer_RollBackwardToTheAnchorPoint(t *testing.T) {
	t.Parallel()

	chain := newFakeChain(t)

	for range 6 {
		chain.mine(t)
	}

	idx, db, _ := newDirectIndexer(t, 3)
	retriever := retrieverOf(chain)
	anchor := indexer.BlockPoint{Height: 2, Hash: headerAt(t, chain, 2).Hash}

	// The hash is unknown after Reset: the roll back fills it in...
	require.NoError(t, idx.RollBackward(anchor))

	// ... which the parent check of the next block shows.
	wrongParent := headerAt(t, chain, 3)
	wrongParent.PrevHash = indexer.Hash{0xEE}
	require.ErrorIs(t, idx.RollForward(wrongParent, retriever), indexer.ErrNotContiguous)

	// With the hash known, a roll back to the same point is a no-op that drops the queue.
	require.NoError(t, idx.RollForward(headerAt(t, chain, 3), retriever))
	require.NoError(t, idx.RollForward(headerAt(t, chain, 4), retriever))
	require.NoError(t, idx.RollBackward(anchor))

	// The queue is gone: block 3 can be delivered again, and block 5 cannot be delivered first.
	require.ErrorIs(t, idx.RollForward(headerAt(t, chain, 5), retriever), indexer.ErrNotContiguous)

	for height := int64(3); height <= 6; height++ {
		require.NoError(t, idx.RollForward(headerAt(t, chain, height), retriever))
	}

	// Block 3 is confirmed with the 3rd block above it.
	point, err := db.GetLatestConfirmedPoint()
	require.NoError(t, err)
	require.EqualValues(t, 4, point.Height)
}
