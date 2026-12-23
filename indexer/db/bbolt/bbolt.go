package bbolt

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
)

// The buckets and their keys are documented in the package comment.
var (
	metaBucket             = []byte("Meta")
	latestBlockPointBucket = []byte("LatestBlockPoint")
	confirmedBlocksBucket  = []byte("ConfirmedBlocks")
	blockHeightsBucket     = []byte("BlockHeights")
	txsBucket              = []byte("TXs")
	unprocessedTxsBucket   = []byte("UnprocessedTxs")
	processedTxsBucket     = []byte("ProcessedTxs")
	utxosBucket            = []byte("UTXOs")
	spentUTXOsBucket       = []byte("SpentUTXOs")
	createdUTXOsBucket     = []byte("CreatedUTXOs")
	revertedTxsBucket      = []byte("RevertedTxs")
	confirmedFeeBucket     = []byte("ConfirmedFeeStats")
	headFeeBucket          = []byte("HeadFeeStats")
	runeOutpointsBucket    = []byte("RuneOutpoints")
	spentRunesBucket       = []byte("SpentRuneOutpoints")
	createdRunesBucket     = []byte("CreatedRuneOutpoints")
	runeStatesBucket       = []byte("RuneStates")

	defaultKey = []byte("default")
	configKey  = []byte("config")

	allBuckets = [][]byte{
		metaBucket, latestBlockPointBucket, confirmedBlocksBucket, blockHeightsBucket, txsBucket,
		unprocessedTxsBucket, processedTxsBucket, utxosBucket, spentUTXOsBucket, createdUTXOsBucket, revertedTxsBucket,
		confirmedFeeBucket, headFeeBucket, runeOutpointsBucket, spentRunesBucket, createdRunesBucket, runeStatesBucket,
	}
)

const openTimeout = 2 * time.Second

// BBoltDatabase is the indexer database on a bbolt file.
type BBoltDatabase struct {
	db *bolt.DB
}

var _ indexer.Database = (*BBoltDatabase)(nil)

// NewDatabase opens (creating it when needed) the database file at filePath.
func NewDatabase(filePath string) (*BBoltDatabase, error) {
	db, err := bolt.Open(filePath, 0o600, &bolt.Options{Timeout: openTimeout})
	if err != nil {
		return nil, fmt.Errorf("could not open db: %w", err)
	}

	err = db.Update(func(tx *bolt.Tx) error {
		for _, name := range allBuckets {
			if _, err := tx.CreateBucketIfNotExists(name); err != nil {
				return fmt.Errorf("could not create bucket %s: %w", name, err)
			}
		}

		return nil
	})
	if err != nil {
		_ = db.Close()

		return nil, err
	}

	return &BBoltDatabase{db: db}, nil
}

// Close closes the database file.
func (bd *BBoltDatabase) Close() error {
	return bd.db.Close()
}

// CheckMeta implements indexer.Database.
func (bd *BBoltDatabase) CheckMeta(meta indexer.Meta) error {
	return bd.db.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(metaBucket)

		if data := bucket.Get(configKey); data != nil {
			var stored indexer.Meta
			if err := json.Unmarshal(data, &stored); err != nil {
				return fmt.Errorf("decode stored config: %w", err)
			}

			if stored.SchemaVersion != meta.SchemaVersion {
				return fmt.Errorf("%w: stored schema %d, this version writes %d", indexer.ErrSchemaMismatch,
					stored.SchemaVersion, meta.SchemaVersion)
			}

			if !reflect.DeepEqual(stored, meta) {
				return fmt.Errorf("%w: stored network %q with %d addresses, configured %q with %d",
					indexer.ErrStoreMismatch, stored.Network, len(stored.Scripts), meta.Network, len(meta.Scripts))
			}

			return nil
		}

		return put(bucket, configKey, meta)
	})
}

// GetLatestConfirmedPoint implements indexer.StorageHandler.
func (bd *BBoltDatabase) GetLatestConfirmedPoint() (*indexer.BlockPoint, error) {
	var point *indexer.BlockPoint

	err := bd.db.View(func(tx *bolt.Tx) (err error) {
		point, err = latestPoint(tx)

		return err
	})

	return point, err
}

// GetConfirmedBlockByHeight implements indexer.StorageHandler.
func (bd *BBoltDatabase) GetConfirmedBlockByHeight(height int64) (*indexer.Block, error) {
	var block *indexer.Block

	err := bd.db.View(func(tx *bolt.Tx) (err error) {
		block, err = blockAt(tx, height)

		return err
	})

	return block, err
}

// GetConfirmedBlockByHash implements indexer.StorageHandler.
func (bd *BBoltDatabase) GetConfirmedBlockByHash(hash indexer.Hash) (*indexer.Block, error) {
	var block *indexer.Block

	err := bd.db.View(func(tx *bolt.Tx) error {
		height, err := heightOf(tx, hash)
		if err != nil {
			return err
		}

		block, err = blockAt(tx, height)

		return err
	})

	return block, err
}

// GetBlockHash implements indexer.StorageHandler.
func (bd *BBoltDatabase) GetBlockHash(height int64) (indexer.Hash, error) {
	block, err := bd.GetConfirmedBlockByHeight(height)
	if err != nil {
		return indexer.Hash{}, err
	}

	return block.Hash, nil
}

// GetBlockHeight implements indexer.StorageHandler.
func (bd *BBoltDatabase) GetBlockHeight(hash indexer.Hash) (int64, error) {
	var height int64

	err := bd.db.View(func(tx *bolt.Tx) (err error) {
		height, err = heightOf(tx, hash)

		return err
	})

	return height, err
}

// GetUTXOs implements indexer.StorageHandler.
func (bd *BBoltDatabase) GetUTXOs(asOfHeight int64) ([]*indexer.UTXO, error) {
	return bd.getUTXOs("", asOfHeight)
}

// GetUTXOsByAddress implements indexer.StorageHandler.
func (bd *BBoltDatabase) GetUTXOsByAddress(address string, asOfHeight int64) ([]*indexer.UTXO, error) {
	return bd.getUTXOs(address, asOfHeight)
}

func (bd *BBoltDatabase) getUTXOs(address string, asOfHeight int64) ([]*indexer.UTXO, error) {
	var result []*indexer.UTXO

	err := bd.db.View(func(tx *bolt.Tx) (err error) {
		if err := checkIndexed(tx, asOfHeight); err != nil {
			return err
		}

		result, err = utxosAt(tx, address, asOfHeight)

		return err
	})
	if err != nil {
		return nil, err
	}

	return result, nil
}

// utxosAt returns the outputs that were unspent at the end of the block at asOfHeight, of all
// addresses when address is empty.
func utxosAt(tx *bolt.Tx, address string, asOfHeight int64) ([]*indexer.UTXO, error) {
	type keyed struct {
		key  []byte
		utxo *indexer.UTXO
	}

	var found []keyed

	keep := func(_, v []byte) error {
		var utxo indexer.UTXO
		if err := json.Unmarshal(v, &utxo); err != nil {
			return fmt.Errorf("decode utxo: %w", err)
		}

		if utxo.Height > asOfHeight || (address != "" && utxo.Address != address) {
			return nil
		}

		// Unspent as of asOfHeight, whatever happened to it later.
		utxo.SpentHeight, utxo.SpentBy = 0, nil

		found = append(found, keyed{key: outpointKey(utxo.Outpoint()), utxo: &utxo})

		return nil
	}

	// The live set, plus what was spent after asOfHeight: only the rows of the spent history
	// above it are read.
	if err := tx.Bucket(utxosBucket).ForEach(keep); err != nil {
		return nil, err
	}

	spent := tx.Bucket(spentUTXOsBucket).Cursor()
	for k, v := spent.Seek(heightKey(asOfHeight + 1)); k != nil; k, v = spent.Next() {
		if err := keep(k, v); err != nil {
			return nil, err
		}
	}

	sort.Slice(found, func(a, b int) bool { return bytes.Compare(found[a].key, found[b].key) < 0 })

	result := make([]*indexer.UTXO, 0, len(found))
	for _, f := range found {
		result = append(result, f.utxo)
	}

	return result, nil
}

// GetTx implements indexer.StorageHandler.
func (bd *BBoltDatabase) GetTx(txid indexer.Hash) (*indexer.Tx, error) {
	var result *indexer.Tx

	err := bd.db.View(func(tx *bolt.Tx) (err error) {
		result, err = txByID(tx, txid)

		return err
	})

	return result, err
}

// GetRevertedTxs implements indexer.StorageHandler.
func (bd *BBoltDatabase) GetRevertedTxs() ([]*indexer.RevertedTx, error) {
	result := []*indexer.RevertedTx{}

	err := bd.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(revertedTxsBucket).ForEach(func(_, v []byte) error {
			var reverted indexer.RevertedTx
			if err := json.Unmarshal(v, &reverted); err != nil {
				return fmt.Errorf("decode reverted tx: %w", err)
			}

			result = append(result, &reverted)

			return nil
		})
	})
	if err != nil {
		return nil, err
	}

	return result, nil
}

// GetUnprocessedConfirmedTxs implements indexer.Database.
func (bd *BBoltDatabase) GetUnprocessedConfirmedTxs(maxCnt int) ([]*indexer.Tx, error) {
	result := []*indexer.Tx{}

	err := bd.db.View(func(tx *bolt.Tx) error {
		cursor := tx.Bucket(unprocessedTxsBucket).Cursor()

		for k, v := cursor.First(); k != nil; k, v = cursor.Next() {
			var txid indexer.Hash
			if err := txid.SetBytes(reverse(v)); err != nil {
				return fmt.Errorf("outbox entry: %w", err)
			}

			stored, err := txByID(tx, txid)
			if err != nil {
				return fmt.Errorf("outbox entry %s: %w", txid, err)
			}

			result = append(result, stored)

			if maxCnt > 0 && len(result) == maxCnt {
				break
			}
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return result, nil
}

// MarkConfirmedTxsProcessed implements indexer.Database.
func (bd *BBoltDatabase) MarkConfirmedTxsProcessed(txs []*indexer.Tx) error {
	var skipped []indexer.Hash

	err := bd.db.Update(func(tx *bolt.Tx) error {
		for _, t := range txs {
			stored, err := txByID(tx, t.TxID)
			if errors.Is(err, indexer.ErrNotFound) {
				known, err := rememberProcessed(tx, t.TxID)
				if err != nil {
					return err
				}

				if !known {
					skipped = append(skipped, t.TxID)
				}

				continue
			}

			if err != nil {
				return err
			}

			// Found by txid: a transaction that confirmed again elsewhere after a reorg was acted
			// on already, wherever it sits now.
			pos := txPosition(stored.Height, stored.Index)
			unprocessed := tx.Bucket(unprocessedTxsBucket)

			if unprocessed.Get(pos) == nil {
				continue // already processed
			}

			if err := unprocessed.Delete(pos); err != nil {
				return fmt.Errorf("remove from unprocessed txs: %w", err)
			}

			if err := tx.Bucket(processedTxsBucket).Put(pos, hashKey(stored.TxID)); err != nil {
				return fmt.Errorf("move to processed txs: %w", err)
			}
		}

		return nil
	})
	if err != nil {
		return err
	}

	if len(skipped) > 0 {
		return &indexer.UnknownTxsError{TxIDs: skipped}
	}

	return nil
}

// rememberProcessed records that the consumer acted on a transaction that a deep reorg removed,
// so it is not offered again when it confirms again. It reports whether the txid is reverted.
func rememberProcessed(tx *bolt.Tx, txid indexer.Hash) (bool, error) {
	bucket := tx.Bucket(revertedTxsBucket)

	data := bucket.Get(hashKey(txid))
	if data == nil {
		return false, nil
	}

	var reverted indexer.RevertedTx
	if err := json.Unmarshal(data, &reverted); err != nil {
		return false, fmt.Errorf("decode reverted tx: %w", err)
	}

	reverted.Processed = true

	return true, put(bucket, hashKey(txid), &reverted)
}

// ApplyConfirmedBlock implements indexer.Database.
func (bd *BBoltDatabase) ApplyConfirmedBlock(update *indexer.ConfirmedBlockUpdate) ([]*indexer.Tx, error) {
	var relevant []*indexer.Tx

	err := bd.db.Update(func(tx *bolt.Tx) error {
		relevant = nil
		block := update.Block

		latest, err := latestPoint(tx)
		if err != nil {
			return err
		}

		if latest != nil && (block.Height != latest.Height+1 || block.PrevHash != latest.Hash) {
			return fmt.Errorf("%w: block (%d, %s) after (%d, %s)", indexer.ErrNotContiguous,
				block.Height, block.Hash, latest.Height, latest.Hash)
		}

		// Before the transactions and outputs are stored, as it sets their runes.
		if update.Rune != nil {
			if err := applyRunes(tx, update); err != nil {
				return err
			}
		}

		// Outputs first, so an output spent later in the same block is stored and then spent.
		creators := make(map[indexer.Hash]struct{}, len(update.Created))
		created := make(map[indexer.Outpoint]struct{}, len(update.Created))

		for _, utxo := range update.Created {
			creators[utxo.TxID] = struct{}{}
			created[utxo.Outpoint()] = struct{}{}

			if err := put(tx.Bucket(utxosBucket), outpointKey(utxo.Outpoint()), utxo); err != nil {
				return err
			}

			createdKey := heightOutpointKey(block.Height, utxo.Outpoint())
			if err := tx.Bucket(createdUTXOsBucket).Put(createdKey, []byte{1}); err != nil {
				return fmt.Errorf("created utxo index write error: %w", err)
			}
		}

		// A coin the node says is ours but the indexer never saw created predates the start height.
		// It decides nothing about credits; it only stops the indexer rather than run on a UTXO set
		// with a hole.
		for _, op := range update.ClaimedInputs {
			if _, inBlock := created[op]; inBlock {
				continue
			}

			if tx.Bucket(utxosBucket).Get(outpointKey(op)) == nil {
				return fmt.Errorf("%w: input %s of block %d", indexer.ErrStartHeightTooHigh, op, block.Height)
			}
		}

		// A transaction is relevant when it pays an address of interest or spends an output of our
		// own set; the prevouts the node reported are not consulted.
		block.TxIDs = []indexer.Hash{}

		for _, t := range update.Txs {
			_, isRelevant := creators[t.TxID]

			if !t.Coinbase {
				for _, in := range t.Inputs {
					spent, err := spendUTXO(tx, indexer.Outpoint{TxID: in.TxID, Vout: in.Vout}, t.TxID, block.Height)
					if err != nil {
						return err
					}

					isRelevant = isRelevant || spent
				}
			}

			if !isRelevant {
				continue
			}

			if err := storeTx(tx, t); err != nil {
				return err
			}

			relevant = append(relevant, t)
			block.TxIDs = append(block.TxIDs, t.TxID)
		}

		if err := put(tx.Bucket(confirmedBlocksBucket), heightKey(block.Height), block); err != nil {
			return err
		}

		if err := tx.Bucket(blockHeightsBucket).Put(hashKey(block.Hash), heightKey(block.Height)); err != nil {
			return fmt.Errorf("block height write error: %w", err)
		}

		if err := storeFeeStats(tx, update); err != nil {
			return err
		}

		return put(tx.Bucket(latestBlockPointBucket), defaultKey, block.Point())
	})
	if err != nil {
		return nil, err
	}

	return relevant, nil
}

// spendUTXO moves an output of the live set to the spent history; it reports whether the
// outpoint was one of ours.
func spendUTXO(tx *bolt.Tx, op indexer.Outpoint, by indexer.Hash, height int64) (bool, error) {
	live := tx.Bucket(utxosBucket)
	key := outpointKey(op)

	data := live.Get(key)
	if data == nil {
		return false, nil // not ours, or created before the indexer started
	}

	var utxo indexer.UTXO
	if err := json.Unmarshal(data, &utxo); err != nil {
		return false, fmt.Errorf("decode utxo: %w", err)
	}

	utxo.SpentHeight = height
	utxo.SpentBy = &by

	if err := live.Delete(key); err != nil {
		return false, fmt.Errorf("delete utxo error: %w", err)
	}

	return true, put(tx.Bucket(spentUTXOsBucket), heightOutpointKey(height, op), &utxo)
}

// storeTx writes a confirmed transaction and queues it in the outbox. A transaction that was
// processed before a deep reorg removed it goes straight to the processed queue: its consumer
// has acted on it already.
func storeTx(tx *bolt.Tx, t *indexer.Tx) error {
	if err := put(tx.Bucket(txsBucket), hashKey(t.TxID), t); err != nil {
		return err
	}

	queue := unprocessedTxsBucket

	if data := tx.Bucket(revertedTxsBucket).Get(hashKey(t.TxID)); data != nil {
		var reverted indexer.RevertedTx
		if err := json.Unmarshal(data, &reverted); err != nil {
			return fmt.Errorf("decode reverted tx: %w", err)
		}

		if reverted.Processed {
			queue = processedTxsBucket
		}

		// It is confirmed again: the record of the revert has done its job.
		if err := tx.Bucket(revertedTxsBucket).Delete(hashKey(t.TxID)); err != nil {
			return err
		}
	}

	if err := tx.Bucket(queue).Put(txPosition(t.Height, t.Index), hashKey(t.TxID)); err != nil {
		return fmt.Errorf("outbox write error: %w", err)
	}

	return nil
}

// RevertTo implements indexer.Database.
func (bd *BBoltDatabase) RevertTo(point indexer.BlockPoint) error {
	return bd.db.Update(func(tx *bolt.Tx) error {
		latest, err := latestPoint(tx)
		if err != nil {
			return err
		}

		if latest == nil || point.Height >= latest.Height {
			return fmt.Errorf("%w: nothing to revert above %s", indexer.ErrNotFound, point)
		}

		keepPoint, err := checkRevertPoint(tx, point)
		if err != nil {
			return err
		}

		if err := removeBlocksAbove(tx, point.Height); err != nil {
			return err
		}

		if err := revertUTXOs(tx, point.Height); err != nil {
			return err
		}

		if err := revertRunes(tx, point.Height); err != nil {
			return err
		}

		if err := deleteFeeStatsAbove(tx, confirmedFeeBucket, point.Height); err != nil {
			return err
		}

		// Every head block is above the confirmed chain that was cut, so none stays.
		if err := deleteFeeStatsAbove(tx, headFeeBucket, indexer.BeforeGenesisHeight); err != nil {
			return err
		}

		if !keepPoint {
			return tx.Bucket(latestBlockPointBucket).Delete(defaultKey)
		}

		return put(tx.Bucket(latestBlockPointBucket), defaultKey, point)
	})
}

// checkRevertPoint verifies that point is a stored block, or the anchor of the store: the block
// before the first stored one, with whatever hash (then the whole store is emptied and keepPoint
// is false).
func checkRevertPoint(tx *bolt.Tx, point indexer.BlockPoint) (keepPoint bool, err error) {
	block, err := blockAt(tx, point.Height)
	if err == nil {
		if block.Hash != point.Hash {
			return false, fmt.Errorf("%w: stored block at %d is %s, not %s", indexer.ErrNotFound,
				point.Height, block.Hash, point.Hash)
		}

		return true, nil
	}

	if !errors.Is(err, indexer.ErrNotFound) {
		return false, err
	}

	// The block below the first stored one is the anchor of the store: reverting to it, with its
	// hash or with another one (the anchor itself was reorged), removes every stored block, so the
	// store is emptied. It is the only height below the store that is accepted.
	first, _ := tx.Bucket(confirmedBlocksBucket).Cursor().First()
	if first == nil || keyHeight(first) != point.Height+1 {
		return false, fmt.Errorf("%w: %s is not in the store", indexer.ErrNotFound, point)
	}

	return false, nil
}

func removeBlocksAbove(tx *bolt.Tx, height int64) error {
	blocks := tx.Bucket(confirmedBlocksBucket)
	cursor := blocks.Cursor()

	var doomed []*indexer.Block

	for k, v := cursor.Seek(heightKey(height + 1)); k != nil; k, v = cursor.Next() {
		var block indexer.Block
		if err := json.Unmarshal(v, &block); err != nil {
			return fmt.Errorf("decode block: %w", err)
		}

		doomed = append(doomed, &block)
	}

	for _, block := range doomed {
		for _, txid := range block.TxIDs {
			if err := removeTx(tx, txid); err != nil {
				return err
			}
		}

		if err := tx.Bucket(blockHeightsBucket).Delete(hashKey(block.Hash)); err != nil {
			return err
		}

		if err := blocks.Delete(heightKey(block.Height)); err != nil {
			return err
		}
	}

	return nil
}

// removeTx drops a transaction from the store and the outbox and records it as reverted.
func removeTx(tx *bolt.Tx, txid indexer.Hash) error {
	stored, err := txByID(tx, txid)
	if err != nil {
		return err
	}

	pos := txPosition(stored.Height, stored.Index)
	processed := tx.Bucket(processedTxsBucket).Get(pos) != nil

	for _, name := range [][]byte{unprocessedTxsBucket, processedTxsBucket} {
		if err := tx.Bucket(name).Delete(pos); err != nil {
			return err
		}
	}

	if err := tx.Bucket(txsBucket).Delete(hashKey(txid)); err != nil {
		return err
	}

	return put(tx.Bucket(revertedTxsBucket), hashKey(txid), &indexer.RevertedTx{
		TxID: txid, Height: stored.Height, BlockHash: stored.BlockHash, Processed: processed,
	})
}

// revertUTXOs undoes the UTXO changes of the blocks above height, walking only the rows above it:
// outputs created above it are deleted, outputs spent above it are live again.
func revertUTXOs(tx *bolt.Tx, height int64) error {
	live := tx.Bucket(utxosBucket)
	created := tx.Bucket(createdUTXOsBucket)
	spent := tx.Bucket(spentUTXOsBucket)

	var (
		createdKeys [][]byte
		spentKeys   [][]byte
		reopen      []*indexer.UTXO
	)

	cursor := created.Cursor()
	for k, _ := cursor.Seek(heightKey(height + 1)); k != nil; k, _ = cursor.Next() {
		createdKeys = append(createdKeys, append([]byte(nil), k...))
	}

	cursor = spent.Cursor()
	for k, v := cursor.Seek(heightKey(height + 1)); k != nil; k, v = cursor.Next() {
		var utxo indexer.UTXO
		if err := json.Unmarshal(v, &utxo); err != nil {
			return fmt.Errorf("decode utxo: %w", err)
		}

		spentKeys = append(spentKeys, append([]byte(nil), k...))

		if utxo.Height <= height {
			utxo.SpentHeight, utxo.SpentBy = 0, nil
			reopen = append(reopen, &utxo)
		}
	}

	for _, k := range createdKeys {
		if err := live.Delete(k[heightKeySize:]); err != nil { // the key is height+outpoint
			return err
		}

		if err := created.Delete(k); err != nil {
			return err
		}
	}

	for _, k := range spentKeys {
		if err := spent.Delete(k); err != nil {
			return err
		}
	}

	for _, utxo := range reopen {
		if err := put(live, outpointKey(utxo.Outpoint()), utxo); err != nil {
			return err
		}
	}

	return nil
}

// checkIndexed fails when the state at the end of the block at height is not known.
func checkIndexed(tx *bolt.Tx, height int64) error {
	latest, err := latestPoint(tx)
	if err != nil {
		return err
	}

	if latest == nil || height > latest.Height {
		return fmt.Errorf("%w: %d", indexer.ErrHeightNotConfirmed, height)
	}

	if first, _ := tx.Bucket(confirmedBlocksBucket).Cursor().First(); first == nil || height < keyHeight(first) {
		return fmt.Errorf("%w: %d", indexer.ErrHeightNotIndexed, height)
	}

	return nil
}

func latestPoint(tx *bolt.Tx) (*indexer.BlockPoint, error) {
	data := tx.Bucket(latestBlockPointBucket).Get(defaultKey)
	if data == nil {
		return nil, nil //nolint:nilnil // no confirmed block yet is not an error
	}

	var point indexer.BlockPoint
	if err := json.Unmarshal(data, &point); err != nil {
		return nil, fmt.Errorf("decode latest block point: %w", err)
	}

	return &point, nil
}

func blockAt(tx *bolt.Tx, height int64) (*indexer.Block, error) {
	if height < 0 {
		return nil, fmt.Errorf("%w: block at height %d", indexer.ErrNotFound, height)
	}

	data := tx.Bucket(confirmedBlocksBucket).Get(heightKey(height))
	if data == nil {
		return nil, fmt.Errorf("%w: block at height %d", indexer.ErrNotFound, height)
	}

	var block indexer.Block
	if err := json.Unmarshal(data, &block); err != nil {
		return nil, fmt.Errorf("decode block: %w", err)
	}

	return &block, nil
}

func heightOf(tx *bolt.Tx, hash indexer.Hash) (int64, error) {
	data := tx.Bucket(blockHeightsBucket).Get(hashKey(hash))
	if len(data) != 8 {
		return 0, fmt.Errorf("%w: block %s", indexer.ErrNotFound, hash)
	}

	return int64(binary.BigEndian.Uint64(data)), nil //nolint:gosec // written from an int64
}

func txByID(tx *bolt.Tx, txid indexer.Hash) (*indexer.Tx, error) {
	data := tx.Bucket(txsBucket).Get(hashKey(txid))
	if data == nil {
		return nil, fmt.Errorf("%w: tx %s", indexer.ErrNotFound, txid)
	}

	var result indexer.Tx
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, fmt.Errorf("decode tx: %w", err)
	}

	return &result, nil
}

func put(bucket *bolt.Bucket, key []byte, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("could not marshal record: %w", err)
	}

	if err := bucket.Put(key, data); err != nil {
		return fmt.Errorf("write error: %w", err)
	}

	return nil
}

func keyHeight(key []byte) int64 {
	return int64(binary.BigEndian.Uint64(key)) //nolint:gosec // written from an int64
}

// heightKeySize is the size of an encoded height, the prefix of the keys of heightOutpointKey.
const heightKeySize = 8

func heightKey(height int64) []byte {
	key := make([]byte, heightKeySize)
	binary.BigEndian.PutUint64(key, uint64(height)) //nolint:gosec // heights are not negative

	return key
}

func txPosition(height int64, index uint32) []byte {
	key := make([]byte, 12)
	binary.BigEndian.PutUint64(key, uint64(height)) //nolint:gosec // heights are not negative
	binary.BigEndian.PutUint32(key[8:], index)

	return key
}

// hashKey is the hash as the 32 bytes of its usual hex form (the reverse of the internal order).
func hashKey(hash indexer.Hash) []byte {
	return reverse(hash[:])
}

// heightOutpointKey is the key of the rows ordered by height first (SpentUTXOs by spent height,
// CreatedUTXOs by creation height): the height, then the outpoint key.
func heightOutpointKey(height int64, o indexer.Outpoint) []byte {
	return append(heightKey(height), outpointKey(o)...)
}

func outpointKey(o indexer.Outpoint) []byte {
	key := make([]byte, 0, 36)
	key = append(key, hashKey(o.TxID)...)

	return binary.BigEndian.AppendUint32(key, o.Vout)
}

func reverse(b []byte) []byte {
	out := make([]byte, len(b))
	for i := range b {
		out[len(b)-1-i] = b[i]
	}

	return out
}
