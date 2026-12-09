package bbolt

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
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
	revertedTxsBucket      = []byte("RevertedTxs")

	defaultKey = []byte("default")
	configKey  = []byte("config")

	allBuckets = [][]byte{
		metaBucket, latestBlockPointBucket, confirmedBlocksBucket, blockHeightsBucket, txsBucket,
		unprocessedTxsBucket, processedTxsBucket, utxosBucket, revertedTxsBucket,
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
	result := []*indexer.UTXO{}

	err := bd.db.View(func(tx *bolt.Tx) error {
		latest, err := latestPoint(tx)
		if err != nil {
			return err
		}

		if latest == nil || asOfHeight > latest.Height {
			return fmt.Errorf("%w: %d", indexer.ErrHeightNotConfirmed, asOfHeight)
		}

		if first, _ := tx.Bucket(confirmedBlocksBucket).Cursor().First(); first == nil ||
			asOfHeight < keyHeight(first) {
			return fmt.Errorf("%w: %d", indexer.ErrHeightNotIndexed, asOfHeight)
		}

		// The keys are (txid, vout) in big-endian, so the cursor order is the result order.
		cursor := tx.Bucket(utxosBucket).Cursor()

		for k, v := cursor.First(); k != nil; k, v = cursor.Next() {
			var utxo indexer.UTXO
			if err := json.Unmarshal(v, &utxo); err != nil {
				return fmt.Errorf("decode utxo: %w", err)
			}

			if !unspentAt(&utxo, asOfHeight) || (address != "" && utxo.Address != address) {
				continue
			}

			// Unspent as of asOfHeight, whatever happened to it later.
			utxo.SpentHeight, utxo.SpentBy = 0, nil

			result = append(result, &utxo)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return result, nil
}

func unspentAt(u *indexer.UTXO, height int64) bool {
	return u.Height <= height && (u.SpentHeight == 0 || u.SpentHeight > height)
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
	return bd.db.Update(func(tx *bolt.Tx) error {
		for _, t := range txs {
			stored, err := txByID(tx, t.TxID)
			if err != nil {
				return fmt.Errorf("mark %s processed: %w", t.TxID, err)
			}

			if stored.Height != t.Height || stored.BlockHash != t.BlockHash || stored.Index != t.Index {
				return fmt.Errorf("mark %s processed: %w: stored at (%d, %s), not (%d, %s)", t.TxID,
					indexer.ErrNotFound, stored.Height, stored.BlockHash, t.Height, t.BlockHash)
			}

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
}

// ApplyConfirmedBlock implements indexer.Database.
func (bd *BBoltDatabase) ApplyConfirmedBlock(update *indexer.ConfirmedBlockUpdate) error {
	return bd.db.Update(func(tx *bolt.Tx) error {
		block := update.Block

		latest, err := latestPoint(tx)
		if err != nil {
			return err
		}

		if latest != nil && (block.Height != latest.Height+1 || block.PrevHash != latest.Hash) {
			return fmt.Errorf("%w: block (%d, %s) after (%d, %s)", indexer.ErrNotContiguous,
				block.Height, block.Hash, latest.Height, latest.Hash)
		}

		if err := put(tx.Bucket(confirmedBlocksBucket), heightKey(block.Height), block); err != nil {
			return err
		}

		if err := tx.Bucket(blockHeightsBucket).Put(hashKey(block.Hash), heightKey(block.Height)); err != nil {
			return fmt.Errorf("block height write error: %w", err)
		}

		for _, t := range update.Txs {
			if err := storeTx(tx, t); err != nil {
				return err
			}
		}

		// Outputs first, so an output spent later in the same block is stored and then marked.
		for _, utxo := range update.Created {
			if err := put(tx.Bucket(utxosBucket), outpointKey(utxo.Outpoint()), utxo); err != nil {
				return err
			}
		}

		for _, spend := range update.Spent {
			if err := markSpent(tx, spend, block.Height); err != nil {
				return err
			}
		}

		return put(tx.Bucket(latestBlockPointBucket), defaultKey, block.Point())
	})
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
	}

	if err := tx.Bucket(queue).Put(txPosition(t.Height, t.Index), hashKey(t.TxID)); err != nil {
		return fmt.Errorf("outbox write error: %w", err)
	}

	return nil
}

func markSpent(tx *bolt.Tx, spend indexer.Spend, height int64) error {
	bucket := tx.Bucket(utxosBucket)
	key := outpointKey(spend.Outpoint)

	data := bucket.Get(key)
	if data == nil {
		return nil // created before the indexer started
	}

	var utxo indexer.UTXO
	if err := json.Unmarshal(data, &utxo); err != nil {
		return fmt.Errorf("decode utxo: %w", err)
	}

	if utxo.SpentHeight != 0 {
		return nil
	}

	utxo.SpentHeight = height
	by := spend.By
	utxo.SpentBy = &by

	return put(bucket, key, &utxo)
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

		if !keepPoint {
			return tx.Bucket(latestBlockPointBucket).Delete(defaultKey)
		}

		return put(tx.Bucket(latestBlockPointBucket), defaultKey, point)
	})
}

// checkRevertPoint verifies that point is a stored block, or the parent of the first stored
// block (then the whole store is emptied and keepPoint is false).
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

	first, err := blockAt(tx, point.Height+1)
	if err != nil || first.PrevHash != point.Hash {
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

// revertUTXOs deletes the outputs created above height and reopens those spent above it.
func revertUTXOs(tx *bolt.Tx, height int64) error {
	bucket := tx.Bucket(utxosBucket)
	remove := [][]byte{}
	reopen := map[string]*indexer.UTXO{}

	err := bucket.ForEach(func(k, v []byte) error {
		var utxo indexer.UTXO
		if err := json.Unmarshal(v, &utxo); err != nil {
			return fmt.Errorf("decode utxo: %w", err)
		}

		switch {
		case utxo.Height > height:
			remove = append(remove, append([]byte(nil), k...))
		case utxo.SpentHeight > height:
			utxo.SpentHeight, utxo.SpentBy = 0, nil
			reopen[string(k)] = &utxo
		}

		return nil
	})
	if err != nil {
		return err
	}

	for _, k := range remove {
		if err := bucket.Delete(k); err != nil {
			return err
		}
	}

	for k, utxo := range reopen {
		if err := put(bucket, []byte(k), utxo); err != nil {
			return err
		}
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

func heightKey(height int64) []byte {
	key := make([]byte, 8)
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
