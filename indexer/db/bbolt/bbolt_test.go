package bbolt_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	indexerbbolt "github.com/Ethernal-Tech/bitcoin-infrastructure/indexer/db/bbolt"
)

func h(b byte) indexer.Hash { return indexer.Hash{b} }

func openDB(t *testing.T, path string) *indexerbbolt.BBoltDatabase {
	t.Helper()

	db, err := indexerbbolt.NewDatabase(path)
	require.NoError(t, err)

	t.Cleanup(func() { _ = db.Close() })

	return db
}

// update builds the update of block height (hash h(height+1), parent h(height)) with one tx that
// pays a UTXO at the address of interest and spends spends.
func update(height int64, spends ...indexer.Outpoint) *indexer.ConfirmedBlockUpdate {
	txid := h(byte(100 + height))
	block := &indexer.Block{Height: height, Hash: h(byte(height + 1)), PrevHash: h(byte(height)), TxCount: 2}

	tx := &indexer.Tx{TxID: txid, Height: height, BlockHash: block.Hash, Index: 1, Fee: 7}
	for _, op := range spends {
		tx.Inputs = append(tx.Inputs, indexer.TxInput{TxID: op.TxID, Vout: op.Vout})
	}

	return &indexer.ConfirmedBlockUpdate{
		Block: block,
		// A transaction that has nothing to do with us comes first.
		Txs: []*indexer.Tx{{TxID: h(byte(200 + height)), Height: height, BlockHash: block.Hash, Coinbase: true}, tx},
		Created: []*indexer.UTXO{{
			TxID: txid, Vout: 0, Value: 1000 * (height + 1), PkScript: indexer.HexBytes{0x51}, Address: "addr", Height: height,
		}},
	}
}

func applyOK(t *testing.T, db *indexerbbolt.BBoltDatabase, up *indexer.ConfirmedBlockUpdate) []*indexer.Tx {
	t.Helper()

	txs, err := db.ApplyConfirmedBlock(up)
	require.NoError(t, err)

	return txs
}

func withParent(u *indexer.ConfirmedBlockUpdate, parent indexer.Hash) *indexer.ConfirmedBlockUpdate {
	u.Block.PrevHash = parent

	return u
}

func outpointOf(height int64) indexer.Outpoint {
	return indexer.Outpoint{TxID: h(byte(100 + height)), Vout: 0}
}

// fill stores blocks first..last; each spends the output of the one before (the first one spends
// nothing).
func fill(t *testing.T, db *indexerbbolt.BBoltDatabase, first, last int64) {
	t.Helper()

	for height := first; height <= last; height++ {
		if height == first {
			applyOK(t, db, update(height))
		} else {
			applyOK(t, db, update(height, outpointOf(height-1)))
		}
	}
}

func TestDatabase_PersistsAcrossReopen(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "db")
	db, err := indexerbbolt.NewDatabase(path)
	require.NoError(t, err)

	fill(t, db, 5, 8)
	require.NoError(t, db.Close())

	db = openDB(t, path)

	point, err := db.GetLatestConfirmedPoint()
	require.NoError(t, err)
	require.Equal(t, &indexer.BlockPoint{Height: 8, Hash: h(9)}, point)

	utxos, err := db.GetUTXOs(8)
	require.NoError(t, err)
	require.Len(t, utxos, 1)
	require.EqualValues(t, 8, utxos[0].Height)
}

func TestDatabase_ReadAPI(t *testing.T) {
	t.Parallel()

	db := openDB(t, filepath.Join(t.TempDir(), "db"))

	point, err := db.GetLatestConfirmedPoint()
	require.NoError(t, err)
	require.Nil(t, point)

	_, err = db.GetUTXOs(0)
	require.ErrorIs(t, err, indexer.ErrHeightNotConfirmed, "an empty store has no confirmed height")

	fill(t, db, 5, 8)

	block, err := db.GetConfirmedBlockByHeight(6)
	require.NoError(t, err)
	require.Equal(t, h(7), block.Hash)

	byHash, err := db.GetConfirmedBlockByHash(h(7))
	require.NoError(t, err)
	require.Equal(t, block, byHash)

	for _, height := range []int64{-1, 4, 9} {
		_, err = db.GetConfirmedBlockByHeight(height)
		require.ErrorIs(t, err, indexer.ErrNotFound)
	}

	_, err = db.GetConfirmedBlockByHash(h(200))
	require.ErrorIs(t, err, indexer.ErrNotFound)

	tx, err := db.GetTx(h(106))
	require.NoError(t, err)
	require.EqualValues(t, 6, tx.Height)

	_, err = db.GetTx(h(1))
	require.ErrorIs(t, err, indexer.ErrNotFound)

	// UTXO set as of each height: only the newest block's output is unspent.
	for height := int64(5); height <= 8; height++ {
		utxos, err := db.GetUTXOs(height)
		require.NoError(t, err)
		require.Len(t, utxos, 1, "as of %d", height)
		require.Equal(t, outpointOf(height), utxos[0].Outpoint())
		require.Zero(t, utxos[0].SpentHeight, "a result is as of the asked height, whatever happened later")
		require.Nil(t, utxos[0].SpentBy)
	}

	_, err = db.GetUTXOs(4)
	require.ErrorIs(t, err, indexer.ErrHeightNotIndexed)

	_, err = db.GetUTXOs(9)
	require.ErrorIs(t, err, indexer.ErrHeightNotConfirmed)

	byAddr, err := db.GetUTXOsByAddress("addr", 8)
	require.NoError(t, err)
	require.Len(t, byAddr, 1)

	none, err := db.GetUTXOsByAddress("elsewhere", 8)
	require.NoError(t, err)
	require.Empty(t, none)
}

func TestDatabase_UTXOsSortedByTxidThenVout(t *testing.T) {
	t.Parallel()

	db := openDB(t, filepath.Join(t.TempDir(), "db"))

	up := update(1)
	// Hash bytes are stored reversed, so the order is that of the hex strings: the first byte
	// of h(x) is the least significant in the string.
	up.Created = nil

	for _, id := range []indexer.Hash{{0, 5}, {9}, {0, 1}, {0, 5}} {
		for _, vout := range []uint32{2, 0, 1} {
			up.Created = append(up.Created, &indexer.UTXO{
				TxID: id, Vout: vout, Value: 1, PkScript: indexer.HexBytes{1}, Height: 1,
			})
		}
	}

	applyOK(t, db, up)

	utxos, err := db.GetUTXOs(1)
	require.NoError(t, err)
	require.Len(t, utxos, 9)

	for i := 1; i < len(utxos); i++ {
		prev, cur := utxos[i-1], utxos[i]
		prevKey, curKey := prev.TxID.String(), cur.TxID.String()
		require.True(t, prevKey < curKey || (prevKey == curKey && prev.Vout < cur.Vout), "%v before %v", prev, cur)
	}
}

func TestDatabase_SpendInTheBlockThatCreatesTheOutput(t *testing.T) {
	t.Parallel()

	db := openDB(t, filepath.Join(t.TempDir(), "db"))

	up := update(1, outpointOf(1)) // spends the output it creates
	applyOK(t, db, up)

	utxos, err := db.GetUTXOs(1)
	require.NoError(t, err)
	require.Empty(t, utxos)
}

func TestDatabase_ApplyRejectsABlockThatDoesNotExtendTheStore(t *testing.T) {
	t.Parallel()

	db := openDB(t, filepath.Join(t.TempDir(), "db"))
	fill(t, db, 1, 3)

	for name, bad := range map[string]*indexer.ConfirmedBlockUpdate{
		"gap":         update(5),
		"repeat":      update(3),
		"wrong child": withParent(update(4), h(77)),
	} {
		_, err := db.ApplyConfirmedBlock(bad)
		require.ErrorIs(t, err, indexer.ErrNotContiguous, name)
	}

	point, err := db.GetLatestConfirmedPoint()
	require.NoError(t, err)
	require.EqualValues(t, 3, point.Height)

	_, err = db.GetConfirmedBlockByHeight(5)
	require.ErrorIs(t, err, indexer.ErrNotFound, "nothing of a rejected block is stored")

	_, err = db.GetTx(h(105))
	require.ErrorIs(t, err, indexer.ErrNotFound)
}

func TestDatabase_Outbox(t *testing.T) {
	t.Parallel()

	db := openDB(t, filepath.Join(t.TempDir(), "db"))
	fill(t, db, 1, 5)

	all, err := db.GetUnprocessedConfirmedTxs(0)
	require.NoError(t, err)
	require.Len(t, all, 5)

	for i, tx := range all { // oldest first
		require.EqualValues(t, i+1, tx.Height)
	}

	two, err := db.GetUnprocessedConfirmedTxs(2)
	require.NoError(t, err)
	require.Equal(t, all[:2], two)

	require.NoError(t, db.MarkConfirmedTxsProcessed(two))
	require.NoError(t, db.MarkConfirmedTxsProcessed(two), "marking again is a no-op")

	rest, err := db.GetUnprocessedConfirmedTxs(0)
	require.NoError(t, err)
	require.Equal(t, all[2:], rest)

	// The record stays readable by txid after it is processed.
	_, err = db.GetTx(all[0].TxID)
	require.NoError(t, err)

	// A tx that is not stored is reported, and the rest of the batch is still marked.
	stranger := *all[3]
	stranger.TxID = h(250)
	err = db.MarkConfirmedTxsProcessed([]*indexer.Tx{&stranger, all[2]})
	require.ErrorIs(t, err, indexer.ErrNotFound)

	rest, err = db.GetUnprocessedConfirmedTxs(0)
	require.NoError(t, err)
	require.Equal(t, all[3:], rest, "the known tx of the batch was marked despite the unknown one")

	// A tx is found by its txid, wherever it sits now.
	moved := *all[3]
	moved.Height = 99
	require.NoError(t, db.MarkConfirmedTxsProcessed([]*indexer.Tx{&moved}))
}

func TestDatabase_MarkProcessedRemembersTxsRevertedMeanwhile(t *testing.T) {
	t.Parallel()

	db := openDB(t, filepath.Join(t.TempDir(), "db"))
	fill(t, db, 1, 4)

	batch, err := db.GetUnprocessedConfirmedTxs(0) // the consumer reads heights 1..4
	require.NoError(t, err)

	// A deep reorg removes heights 3 and 4 before the consumer reports back.
	require.NoError(t, db.RevertTo(indexer.BlockPoint{Height: 2, Hash: h(3)}))

	require.NoError(t, db.MarkConfirmedTxsProcessed(batch), "a reverted tx must not fail the batch")

	// The ones still confirmed are processed.
	left, err := db.GetUnprocessedConfirmedTxs(0)
	require.NoError(t, err)
	require.Empty(t, left)

	// The reverted ones come back on the new chain: already acted on, so not offered again, and
	// the record of the revert is gone once they confirm again.
	next := update(3, outpointOf(2))
	next.Block.Hash = h(33)
	applyOK(t, db, next)

	left, err = db.GetUnprocessedConfirmedTxs(0)
	require.NoError(t, err)
	require.Empty(t, left, "credited once")

	reverted, err := db.GetRevertedTxs()
	require.NoError(t, err)
	require.Len(t, reverted, 1, "only height 4 is still reverted")
	require.Equal(t, h(104), reverted[0].TxID)
	require.True(t, reverted[0].Processed)
}

func TestDatabase_SpendsAreFoundInOwnUTXOsNotInReportedPrevouts(t *testing.T) {
	t.Parallel()

	db := openDB(t, filepath.Join(t.TempDir(), "db"))
	applyOK(t, db, update(1))

	// A tx spends our output while its input carries a foreign prevout, and one claims to spend
	// an output of ours (by script) that is not in our set.
	up := update(2)
	up.Txs[1].Inputs = []indexer.TxInput{
		{TxID: outpointOf(1).TxID, Vout: 0, Prevout: &indexer.TxOutput{PkScript: indexer.HexBytes{0x99}}},
	}
	up.Created = nil

	relevant := applyOK(t, db, up)
	require.Len(t, relevant, 1)
	require.Equal(t, up.Txs[1].TxID, relevant[0].TxID)

	utxos, err := db.GetUTXOs(2)
	require.NoError(t, err)
	require.Empty(t, utxos, "the output is spent whatever the node says its script was")

	liar := update(3)
	liar.Created = nil
	liar.Txs[1].Inputs = []indexer.TxInput{
		{TxID: h(77), Vout: 0, Prevout: &indexer.TxOutput{PkScript: indexer.HexBytes{0x51}, Address: "addr"}},
	}

	require.Empty(t, applyOK(t, db, liar), "a prevout script that claims to be ours does not make the tx relevant")
}

func TestDatabase_LiveBucketHoldsOnlyUnspentOutputs(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "db")
	db, err := indexerbbolt.NewDatabase(path)
	require.NoError(t, err)

	fill(t, db, 1, 6) // each block spends the output of the one before

	// created at 2, spent at 3: present as of 2 only; the history is queried, the live set is not.
	for height, want := range map[int64]int{1: 1, 2: 1, 3: 1, 6: 1} {
		utxos, err := db.GetUTXOs(height)
		require.NoError(t, err)
		require.Len(t, utxos, want, "as of %d", height)
		require.Equal(t, outpointOf(height), utxos[0].Outpoint())
	}

	require.NoError(t, db.Close())

	raw, err := bolt.Open(path, 0o600, nil)
	require.NoError(t, err)

	defer raw.Close()

	require.NoError(t, raw.View(func(tx *bolt.Tx) error {
		require.Equal(t, 1, tx.Bucket([]byte("UTXOs")).Stats().KeyN, "the live set holds only the unspent output")
		require.Equal(t, 5, tx.Bucket([]byte("SpentUTXOs")).Stats().KeyN, "spent outputs are in the history")

		return nil
	}))
}

func TestDatabase_CreateAndSpendAcrossHeightsThenRevert(t *testing.T) {
	t.Parallel()

	db := openDB(t, filepath.Join(t.TempDir(), "db"))

	applyOK(t, db, update(1))
	applyOK(t, db, update(2, outpointOf(1)))                // spends 1, creates 2
	applyOK(t, db, update(3))                               // creates 3
	applyOK(t, db, update(4, outpointOf(2), outpointOf(3))) // spends 2 and 3, creates 4

	ops := func(height int64) []indexer.Outpoint {
		utxos, err := db.GetUTXOs(height)
		require.NoError(t, err)

		out := make([]indexer.Outpoint, len(utxos))
		for i, u := range utxos {
			out[i] = u.Outpoint()
		}

		return out
	}

	require.Equal(t, []indexer.Outpoint{outpointOf(1)}, ops(1))
	require.ElementsMatch(t, []indexer.Outpoint{outpointOf(2)}, ops(2))
	require.ElementsMatch(t, []indexer.Outpoint{outpointOf(2), outpointOf(3)}, ops(3))
	require.Equal(t, []indexer.Outpoint{outpointOf(4)}, ops(4))

	// Revert to 2: the output of 3 and 4 are gone, the output of 2 (spent at 4) is live again.
	require.NoError(t, db.RevertTo(indexer.BlockPoint{Height: 2, Hash: h(3)}))
	require.Equal(t, []indexer.Outpoint{outpointOf(2)}, ops(2))

	// Revert to 1: the output of 1 (spent at 2) is live again.
	require.NoError(t, db.RevertTo(indexer.BlockPoint{Height: 1, Hash: h(2)}))
	require.Equal(t, []indexer.Outpoint{outpointOf(1)}, ops(1))

	// And the next block can spend it again.
	next := update(2, outpointOf(1))
	next.Block.Hash = h(22)
	applyOK(t, db, next)
	require.Equal(t, []indexer.Outpoint{outpointOf(2)}, ops(2))
}

func TestDatabase_FailureInTheMiddleOfABlockStoresNothing(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "db")
	db, err := indexerbbolt.NewDatabase(path)
	require.NoError(t, err)

	fill(t, db, 1, 2)
	require.NoError(t, db.Close())

	// Corrupt the record of a reverted tx that block 3 would store: its write fails after the
	// block's outputs and spends were already applied in the transaction.
	raw, err := bolt.Open(path, 0o600, nil)
	require.NoError(t, err)

	txid := h(103)
	key := make([]byte, 32)

	for i := range key {
		key[i] = txid[31-i]
	}

	require.NoError(t, raw.Update(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("RevertedTxs")).Put(key, []byte("{not json"))
	}))
	require.NoError(t, raw.Close())

	db = openDB(t, path)

	_, err = db.ApplyConfirmedBlock(update(3, outpointOf(2)))
	require.Error(t, err)

	point, err := db.GetLatestConfirmedPoint()
	require.NoError(t, err)
	require.EqualValues(t, 2, point.Height)

	utxos, err := db.GetUTXOs(2)
	require.NoError(t, err)
	require.Len(t, utxos, 1)
	require.Equal(t, outpointOf(2), utxos[0].Outpoint(), "the spend of block 3 was rolled back")

	outbox, err := db.GetUnprocessedConfirmedTxs(0)
	require.NoError(t, err)
	require.Len(t, outbox, 2)

	_, err = db.GetConfirmedBlockByHeight(3)
	require.ErrorIs(t, err, indexer.ErrNotFound)

	_, err = db.GetTx(txid)
	require.ErrorIs(t, err, indexer.ErrNotFound)
}

func TestDatabase_RevertTo(t *testing.T) {
	t.Parallel()

	db := openDB(t, filepath.Join(t.TempDir(), "db"))
	fill(t, db, 3, 8)

	processed, err := db.GetUnprocessedConfirmedTxs(4) // heights 3..6
	require.NoError(t, err)
	require.NoError(t, db.MarkConfirmedTxsProcessed(processed))

	// Points that are not in the store change nothing.
	for name, point := range map[string]indexer.BlockPoint{
		"wrong hash":      {Height: 5, Hash: h(99)},
		"unknown height":  {Height: 20, Hash: h(21)},
		"below the store": {Height: 1, Hash: h(2)},
		"the latest":      {Height: 8, Hash: h(9)},
	} {
		require.Error(t, db.RevertTo(point), name)
	}

	latest, err := db.GetLatestConfirmedPoint()
	require.NoError(t, err)
	require.EqualValues(t, 8, latest.Height)

	require.NoError(t, db.RevertTo(indexer.BlockPoint{Height: 5, Hash: h(6)}))

	latest, err = db.GetLatestConfirmedPoint()
	require.NoError(t, err)
	require.Equal(t, &indexer.BlockPoint{Height: 5, Hash: h(6)}, latest)

	for _, height := range []int64{6, 7, 8} {
		_, err = db.GetConfirmedBlockByHeight(height)
		require.ErrorIs(t, err, indexer.ErrNotFound)

		_, err = db.GetBlockHeight(h(byte(height + 1)))
		require.ErrorIs(t, err, indexer.ErrNotFound)
	}

	// The output spent by the removed blocks is unspent again; those they created are gone.
	utxos, err := db.GetUTXOs(5)
	require.NoError(t, err)
	require.Len(t, utxos, 1)
	require.Equal(t, outpointOf(5), utxos[0].Outpoint())

	reverted, err := db.GetRevertedTxs()
	require.NoError(t, err)
	require.Len(t, reverted, 3)

	byID := map[indexer.Hash]bool{}
	for _, r := range reverted {
		byID[r.TxID] = r.Processed
	}

	require.Equal(t, map[indexer.Hash]bool{h(106): true, h(107): false, h(108): false}, byID)

	// The store accepts the next block on the new branch and the outbox holds no ghosts.
	next := update(6) // does not spend the output of block 5 any more
	next.Block.Hash = h(66)
	applyOK(t, db, next)

	utxos, err = db.GetUTXOs(6)
	require.NoError(t, err)
	require.Len(t, utxos, 2, "the output the removed block spent is spendable again")

	outbox, err := db.GetUnprocessedConfirmedTxs(0)
	require.NoError(t, err)
	require.Empty(t, outbox, "tx 106 was processed before the revert and is not offered again")

	// Tx 107 had not been processed: on the new branch it is offered like any new one.
	again := update(7, outpointOf(6))
	again.Block.PrevHash = h(66)
	applyOK(t, db, again)

	outbox, err = db.GetUnprocessedConfirmedTxs(0)
	require.NoError(t, err)
	require.Len(t, outbox, 1)
	require.Equal(t, h(107), outbox[0].TxID)
}

func TestDatabase_RevertToTheParentOfTheFirstBlockEmptiesTheStore(t *testing.T) {
	t.Parallel()

	db := openDB(t, filepath.Join(t.TempDir(), "db"))
	fill(t, db, 3, 5)

	require.NoError(t, db.RevertTo(indexer.BlockPoint{Height: 2, Hash: h(3)}))

	point, err := db.GetLatestConfirmedPoint()
	require.NoError(t, err)
	require.Nil(t, point)

	out, err := db.GetUnprocessedConfirmedTxs(0)
	require.NoError(t, err)
	require.Empty(t, out)

	// Any block can start the store again.
	applyOK(t, db, update(3))
}

func TestDatabase_CheckMeta(t *testing.T) {
	t.Parallel()

	db := openDB(t, filepath.Join(t.TempDir(), "db"))
	meta := indexer.Meta{Network: "regtest", Scripts: []string{"0014aa"}}

	require.NoError(t, db.CheckMeta(meta))
	require.NoError(t, db.CheckMeta(meta))
	require.ErrorIs(t, db.CheckMeta(indexer.Meta{Network: "mainnet", Scripts: meta.Scripts}), indexer.ErrStoreMismatch)
	require.ErrorIs(t, db.CheckMeta(indexer.Meta{Network: "regtest", Scripts: []string{"0014bb"}}),
		indexer.ErrStoreMismatch)
}

func TestDatabase_RefusesToOpenALockedFile(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "db")
	_ = openDB(t, path)

	_, err := indexerbbolt.NewDatabase(path)
	require.Error(t, err, "two processes must not write the same file")
}
