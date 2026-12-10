package indexer_test

import (
	"context"
	"encoding/json"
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

func outboxTxids(t *testing.T, db indexer.Database) []indexer.Hash {
	t.Helper()

	txs, err := db.GetUnprocessedConfirmedTxs(0)
	require.NoError(t, err)

	ids := make([]indexer.Hash, len(txs))
	for i, tx := range txs {
		ids[i] = tx.TxID
	}

	return ids
}

func utxoOutpoints(t *testing.T, db indexer.StorageHandler, height int64) []indexer.Outpoint {
	t.Helper()

	utxos, err := db.GetUTXOs(height)
	require.NoError(t, err)

	ops := make([]indexer.Outpoint, len(utxos))
	for i, u := range utxos {
		ops[i] = u.Outpoint()
	}

	return ops
}

func TestBlockIndexer_ConfirmsAtDepth(t *testing.T) {
	t.Parallel()

	addr, script := testAddress(t, 1)
	chain := newFakeChain(t) // height 0

	chain.mine(t)

	dep, _ := deposit(t, script, 70_000)

	chain.mine(t, dep) // height 2
	chain.mine(t)      // 3

	h := start(t, chain, testConfig(addr), dbPath(t)) // confirmation depth 3

	// Tip 3: block 1 has 3 confirmations; the deposit block (2) has 2.
	waitConfirmed(t, h.db, 1)
	require.Empty(t, outboxTxids(t, h.db), "a block with 2 confirmations must not reach the outbox")

	chain.mine(t) // tip 4: block 2 has 3 confirmations

	waitConfirmed(t, h.db, 2)
	require.Equal(t, []indexer.Hash{dep.Txid}, outboxTxids(t, h.db))

	tx, err := h.db.GetTx(dep.Txid)
	require.NoError(t, err)
	require.EqualValues(t, 2, tx.Height)
	require.EqualValues(t, 1, tx.Index)
	require.EqualValues(t, 1000, tx.Fee)
	require.Equal(t, addr, tx.Outputs[0].Address)

	requireNoFatal(t, h)
}

func TestBlockIndexer_UTXOsAsOfHeightSortedAndSpends(t *testing.T) {
	t.Parallel()

	addr, script := testAddress(t, 1)
	_, other := testAddress(t, 2)
	chain := newFakeChain(t)

	dep1, coins1 := deposit(t, script, 10_000)
	dep2, coins2 := deposit(t, script, 20_000)

	// The spend takes the first coin and pays a foreign address, change comes back to us.
	spend, _ := payTx(t, []coin{coins1, coins2}, wire.NewTxOut(25_000, other), wire.NewTxOut(4_000, script))

	chain.mine(t)        // 1
	chain.mine(t, dep1)  // 2
	chain.mine(t, dep2)  // 3
	chain.mine(t)        // 4
	chain.mine(t, spend) // 5

	for range 5 {
		chain.mine(t) // 6..10
	}

	h := start(t, chain, testConfig(addr), dbPath(t))

	waitConfirmed(t, h.db, 8)

	// As of 4 both deposits are there, sorted by txid then vout.
	utxos, err := h.db.GetUTXOs(4)
	require.NoError(t, err)
	require.Len(t, utxos, 2)
	require.Less(t, utxos[0].TxID.String(), utxos[1].TxID.String())
	require.Zero(t, utxos[0].SpentHeight)

	// As of 5 the spend consumed both and created the change.
	utxos, err = h.db.GetUTXOs(5)
	require.NoError(t, err)
	require.Len(t, utxos, 1)
	require.Equal(t, spend.Txid, utxos[0].TxID)
	require.EqualValues(t, 1, utxos[0].Vout)
	require.EqualValues(t, 4_000, utxos[0].Value)

	byAddr, err := h.db.GetUTXOsByAddress(addr, 4)
	require.NoError(t, err)
	require.Len(t, byAddr, 2)

	byOther, err := h.db.GetUTXOsByAddress("bcrt1other", 4)
	require.NoError(t, err)
	require.Empty(t, byOther)

	// Heights outside what the store holds are errors, not empty sets.
	_, err = h.db.GetUTXOs(9)
	require.ErrorIs(t, err, indexer.ErrHeightNotConfirmed)

	// Both deposits and the spend are in the outbox, in block order.
	require.Equal(t, []indexer.Hash{dep1.Txid, dep2.Txid, spend.Txid}, outboxTxids(t, h.db))
}

func TestBlockIndexer_ReorgWithinConfirmationDepth_TouchesOnlyUnconfirmed(t *testing.T) {
	t.Parallel()

	for _, depth := range []int{1, 2} { // confirmation depth is 3, so 2 is N-1
		addr, script := testAddress(t, 1)
		chain := newFakeChain(t)

		for range 4 {
			chain.mine(t)
		}

		orphaned, _ := deposit(t, script, 50_000)

		// The deposit sits at the tip (depth 1) or one below it (depth 2).
		if depth == 2 {
			chain.mine(t, orphaned)
			chain.mine(t)
		} else {
			chain.mine(t, orphaned)
		}

		h := start(t, chain, testConfig(addr), dbPath(t))
		tip := chain.tipHeight()

		waitConfirmed(t, h.db, tip-2)

		before := make([]indexer.Hash, 0)

		for height := int64(0); height <= tip-2; height++ {
			hash, err := h.db.GetBlockHash(height)
			require.NoError(t, err)

			before = append(before, hash)
		}

		chain.reorg(t, depth) // the new chain has no deposit

		waitConfirmed(t, h.db, tip-2+1)
		requireNoFatal(t, h)

		require.Empty(t, outboxTxids(t, h.db), "a deposit in an orphaned unconfirmed block must never reach the outbox")
		require.Empty(t, utxoOutpoints(t, h.db, tip-2+1))

		for height, hash := range before { // the confirmed blocks did not change
			got, err := h.db.GetBlockHash(int64(height))
			require.NoError(t, err)
			require.Equal(t, hash, got)
		}

		_, err := h.db.GetTx(orphaned.Txid)
		require.ErrorIs(t, err, indexer.ErrNotFound)
	}
}

func TestBlockIndexer_ReorgWithinDepth_DepositReappearsOnceInNewChain(t *testing.T) {
	t.Parallel()

	addr, script := testAddress(t, 1)
	chain := newFakeChain(t)

	for range 4 {
		chain.mine(t)
	}

	dep, _ := deposit(t, script, 50_000)

	chain.mine(t, dep)
	chain.mine(t)

	h := start(t, chain, testConfig(addr), dbPath(t))

	waitConfirmed(t, h.db, chain.tipHeight()-2)
	require.Empty(t, outboxTxids(t, h.db))

	// Two blocks replaced; the deposit is mined again, in the second new block.
	chain.reorg(t, 2, nil, []provider.BlockTx{dep})

	tip := chain.tipHeight()

	waitConfirmed(t, h.db, tip-2)
	chain.mine(t)
	chain.mine(t)
	waitConfirmed(t, h.db, tip)

	require.Equal(t, []indexer.Hash{dep.Txid}, outboxTxids(t, h.db), "credited exactly once")

	stored, err := h.db.GetTx(dep.Txid)
	require.NoError(t, err)
	require.EqualValues(t, 6, stored.Height) // the new block, one higher than the orphaned one
	requireNoFatal(t, h)
}

func TestBlockIndexer_DeepReorgIsFatalByDefault(t *testing.T) {
	t.Parallel()

	// Confirmation depth 3: replacing 3 blocks replaces a confirmed one; so does replacing 4.
	for _, depth := range []int{3, 4} {
		addr, script := testAddress(t, 1)
		chain := newFakeChain(t)

		for range 4 {
			chain.mine(t)
		}

		dep, _ := deposit(t, script, 50_000)

		chain.mine(t, dep) // height 5
		chain.mine(t)
		chain.mine(t)

		h := start(t, chain, testConfig(addr), dbPath(t))

		waitConfirmed(t, h.db, 5)

		chain.reorg(t, depth)

		select {
		case err := <-h.syncer.ErrorCh():
			require.ErrorIs(t, err, indexer.ErrBlockIndexerFatal)
			require.ErrorIs(t, err, indexer.ErrDeepReorg)
		case <-time.After(10 * time.Second):
			require.FailNow(t, "deep reorg did not stop the indexer", "depth %d", depth)
		}

		// Nothing was changed on the way: the deposit stays in the confirmed view.
		point, err := h.db.GetLatestConfirmedPoint()
		require.NoError(t, err)
		require.EqualValues(t, 5, point.Height)
		require.Equal(t, []indexer.Hash{dep.Txid}, outboxTxids(t, h.db))
	}
}

func TestBlockIndexer_DeepReorgRevertPolicy(t *testing.T) {
	t.Parallel()

	addr, script := testAddress(t, 1)
	_, other := testAddress(t, 2)
	chain := newFakeChain(t)

	dep, depCoin := deposit(t, script, 50_000)
	spend, _ := payTx(t, []coin{depCoin}, wire.NewTxOut(40_000, other))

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
	require.Equal(t, []indexer.Hash{dep.Txid, spend.Txid}, outboxTxids(t, h.db))
	require.Empty(t, utxoOutpoints(t, h.db, 6))

	// The consumer has acted on the deposit.
	stored, err := h.db.GetTx(dep.Txid)
	require.NoError(t, err)
	require.NoError(t, h.db.MarkConfirmedTxsProcessed([]*indexer.Tx{stored}))

	// A reorg of 7 blocks: the deposit comes back one block later, the spend is gone.
	chain.reorg(t, 7, nil, []provider.BlockTx{dep}) // new blocks 2..9
	waitConfirmed(t, h.db, 7)
	requireNoFatal(t, h)

	// The deposit confirmed again, which clears its record; the spend is still reverted.
	reverted, err := h.db.GetRevertedTxs()
	require.NoError(t, err)
	require.Len(t, reverted, 1)
	require.Equal(t, spend.Txid, reverted[0].TxID)
	require.False(t, reverted[0].Processed)

	// The deposit coin is unspent again, at its new height, and the spend is gone.
	utxos, err := h.db.GetUTXOs(7)
	require.NoError(t, err)
	require.Len(t, utxos, 1)
	require.Equal(t, depCoin.outpoint.Hash, utxos[0].TxID)
	require.EqualValues(t, 3, utxos[0].Height)
	require.Zero(t, utxos[0].SpentHeight)

	_, err = h.db.GetTx(spend.Txid)
	require.ErrorIs(t, err, indexer.ErrNotFound)

	// Never credited twice: the confirmed-again deposit is not offered to the consumer again.
	require.Empty(t, outboxTxids(t, h.db))

	moved, err := h.db.GetTx(dep.Txid)
	require.NoError(t, err)
	require.EqualValues(t, 3, moved.Height)
}

func TestBlockIndexer_MissingPrevoutsFailClosed(t *testing.T) {
	t.Parallel()

	addr, script := testAddress(t, 1)
	chain := newFakeChain(t)
	dep, _ := deposit(t, script, 50_000)

	chain.mine(t, dep)

	for range 4 {
		chain.mine(t)
	}

	chain.setMissingPrevouts(true)

	h := start(t, chain, testConfig(addr), dbPath(t))

	// The syncer keeps asking for the block, and stores nothing.
	require.Eventually(t, func() bool { return chain.blockFetches() >= 3 }, 10*time.Second, 5*time.Millisecond)

	point, err := h.db.GetLatestConfirmedPoint()
	require.NoError(t, err)
	require.Nil(t, point)
	require.Empty(t, outboxTxids(t, h.db))
	requireNoFatal(t, h)

	// Once the node can serve the prevouts the same block is indexed.
	chain.setMissingPrevouts(false)
	waitConfirmed(t, h.db, 3) // tip 5
	require.Equal(t, []indexer.Hash{dep.Txid}, outboxTxids(t, h.db))
}

// partialBlock hands out a block whose second transaction lacks its prevouts.
type partialBlock struct{ block *provider.Block }

func (p partialBlock) GetBlock(indexer.BlockHeader) (*provider.Block, error) { return p.block, nil }

func TestBlockIndexer_RefusesBlockWithoutPrevouts(t *testing.T) {
	t.Parallel()

	addr, script := testAddress(t, 1)
	db := openDB(t, dbPath(t))

	t.Cleanup(func() { _ = db.Close() })

	cfg := testConfig(addr)
	cfg.ConfirmationBlockCount = 1

	idx, err := indexer.NewBlockIndexer(cfg, db, nil, hclog.NewNullLogger())
	require.NoError(t, err)

	_, err = idx.Reset()
	require.NoError(t, err)

	dep, _ := deposit(t, script, 1_000)
	dep.Prevouts = nil // as if the node had no undo data

	hash := indexer.Hash{1}
	block := &provider.Block{
		BlockHeader: provider.BlockHeader{Hash: hash, Height: 0},
		Txs:         []provider.BlockTx{{Tx: wire.NewMsgTx(2), Coinbase: true}, dep},
	}

	err = idx.RollForward(indexer.BlockHeader{Height: 0, Hash: hash}, partialBlock{block})
	require.ErrorIs(t, err, provider.ErrPrevoutsUnavailable)
	require.NotErrorIs(t, err, indexer.ErrBlockIndexerFatal, "retryable, not fatal")

	point, err := db.GetLatestConfirmedPoint()
	require.NoError(t, err)
	require.Nil(t, point, "nothing is stored for a block with missing prevouts")
	require.Empty(t, outboxTxids(t, db))

	_, err = db.GetConfirmedBlockByHeight(0)
	require.ErrorIs(t, err, indexer.ErrNotFound)
}

func TestBlockIndexer_RollForwardMustExtendTheChain(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)
	chain := newFakeChain(t)
	db := openDB(t, dbPath(t))

	t.Cleanup(func() { _ = db.Close() })

	cfg := testConfig(addr)
	cfg.ConfirmationBlockCount = 1

	idx, err := indexer.NewBlockIndexer(cfg, db, nil, hclog.NewNullLogger())
	require.NoError(t, err)

	_, err = idx.Reset()
	require.NoError(t, err)

	genesis, err := chain.GetBlockHash(t.Context(), 0)
	require.NoError(t, err)

	retriever := retrieverOf(chain)

	require.NoError(t, idx.RollForward(indexer.BlockHeader{Height: 0, Hash: genesis}, retriever))

	// A block of height 1 whose parent is not the stored block, and a block that skips a height.
	err = idx.RollForward(indexer.BlockHeader{Height: 1, Hash: indexer.Hash{9}, PrevHash: indexer.Hash{8}}, retriever)
	require.ErrorIs(t, err, indexer.ErrNotContiguous)
	require.ErrorIs(t, err, indexer.ErrBlockIndexerFatal)

	err = idx.RollForward(indexer.BlockHeader{Height: 5, Hash: indexer.Hash{9}, PrevHash: genesis}, retriever)
	require.ErrorIs(t, err, indexer.ErrBlockIndexerFatal)

	// A roll back to a block it never saw is fatal too.
	err = idx.RollBackward(indexer.BlockPoint{Height: 7, Hash: indexer.Hash{7}})
	require.ErrorIs(t, err, indexer.ErrBlockIndexerFatal)
}

type chainRetriever struct{ chain *fakeChain }

func retrieverOf(c *fakeChain) chainRetriever { return chainRetriever{c} }

func (r chainRetriever) GetBlock(h indexer.BlockHeader) (*provider.Block, error) {
	return r.chain.GetBlockAtHeight(context.Background(), h.Hash, h.Height)
}

func TestBlockIndexer_ConfigValidation(t *testing.T) {
	t.Parallel()

	addr, _ := testAddress(t, 1)
	db := openDB(t, dbPath(t))

	t.Cleanup(func() { _ = db.Close() })

	valid := testConfig(addr)

	tests := map[string]func(*indexer.BlockIndexerConfig){
		"no addresses":       func(c *indexer.BlockIndexerConfig) { c.AddressesOfInterest = nil },
		"bad address":        func(c *indexer.BlockIndexerConfig) { c.AddressesOfInterest = []string{"nope"} },
		"mainnet address":    func(c *indexer.BlockIndexerConfig) { c.Network = common.NetworkMainnet },
		"unknown network":    func(c *indexer.BlockIndexerConfig) { c.Network = "dogenet" },
		"negative start":     func(c *indexer.BlockIndexerConfig) { c.StartHeight = -1 },
		"unknown reorg rule": func(c *indexer.BlockIndexerConfig) { c.DeepReorgPolicy = "ignore" },
	}

	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cfg := valid
			mutate(&cfg)

			_, err := indexer.NewBlockIndexer(cfg, db, nil, nil)
			require.ErrorIs(t, err, indexer.ErrInvalidConfig)
		})
	}

	// Defaults are applied.
	cfg := valid
	cfg.ConfirmationBlockCount = 0

	idx, err := indexer.NewBlockIndexer(cfg, db, nil, nil)
	require.NoError(t, err)
	require.EqualValues(t, 6, idx.Config().ConfirmationBlockCount)
	require.Equal(t, indexer.DeepReorgFatal, idx.Config().DeepReorgPolicy)
}

func TestBlockIndexer_RefusesDatabaseOfAnotherConfiguration(t *testing.T) {
	t.Parallel()

	addr1, _ := testAddress(t, 1)
	addr2, _ := testAddress(t, 2)
	path := dbPath(t)

	db := openDB(t, path)
	_, err := indexer.NewBlockIndexer(testConfig(addr1), db, nil, nil)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	db = openDB(t, path)

	t.Cleanup(func() { _ = db.Close() })

	// Another address set would leave holes in the UTXO set.
	_, err = indexer.NewBlockIndexer(testConfig(addr1, addr2), db, nil, nil)
	require.ErrorIs(t, err, indexer.ErrStoreMismatch)

	// The same set in another order and with a duplicate is the same configuration.
	_, err = indexer.NewBlockIndexer(testConfig(addr1, addr1), db, nil, nil)
	require.NoError(t, err)
}

func TestBlockIndexer_ConfirmedBlockHandlerAndLookups(t *testing.T) {
	t.Parallel()

	addr, script := testAddress(t, 1)
	chain := newFakeChain(t)
	dep, _ := deposit(t, script, 5_000)

	chain.mine(t, dep)
	chain.mine(t)
	chain.mine(t)

	db := openDB(t, dbPath(t))

	t.Cleanup(func() { _ = db.Close() })

	var seen []*indexer.Block

	idx, err := indexer.NewBlockIndexer(testConfig(addr), db,
		func(block *indexer.Block, txs []*indexer.Tx) error {
			seen = append(seen, block)

			return errors.New("handler failures are only logged")
		}, nil)
	require.NoError(t, err)

	syncer := indexer.NewBlockSyncer(chain, idx, indexer.BlockSyncerConfig{PollInterval: 5 * time.Millisecond}, nil, nil)
	require.NoError(t, syncer.Sync())
	t.Cleanup(func() { _ = syncer.Close() })

	waitConfirmed(t, db, 1)
	require.NoError(t, syncer.Close()) // the handler's slice is safe to read once the syncer stopped

	require.Len(t, seen, 2)

	block, err := db.GetConfirmedBlockByHeight(1)
	require.NoError(t, err)
	require.Equal(t, []indexer.Hash{dep.Txid}, block.TxIDs)
	require.EqualValues(t, 2, block.TxCount)

	byHash, err := db.GetConfirmedBlockByHash(block.Hash)
	require.NoError(t, err)
	require.Equal(t, block, byHash)

	height, err := db.GetBlockHeight(block.Hash)
	require.NoError(t, err)
	require.EqualValues(t, 1, height)

	hash, err := db.GetBlockHash(1)
	require.NoError(t, err)
	require.Equal(t, block.Hash, hash)

	_, err = db.GetBlockHash(2) // not confirmed yet
	require.ErrorIs(t, err, indexer.ErrNotFound)

	_, err = db.GetBlockHeight(indexer.Hash{42})
	require.ErrorIs(t, err, indexer.ErrNotFound)

	// The record is human readable JSON with hex hashes.
	raw, err := json.Marshal(block)
	require.NoError(t, err)
	require.Contains(t, string(raw), block.Hash.String())
}
