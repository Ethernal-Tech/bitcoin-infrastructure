package bbolt

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	bolt "go.etcd.io/bbolt"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
)

// SaveHeadFeeStats implements indexer.Database.
func (bd *BBoltDatabase) SaveHeadFeeStats(stats *indexer.BlockFeeStats) error {
	return bd.db.Update(func(tx *bolt.Tx) error {
		latest, err := latestPoint(tx)
		if err != nil {
			return err
		}

		if latest != nil && stats.Height <= latest.Height {
			return fmt.Errorf("%w: head fee statistics at height %d, the latest confirmed block is %d",
				indexer.ErrNotContiguous, stats.Height, latest.Height)
		}

		return putHeadFeeStats(tx, stats)
	})
}

// DeleteHeadFeeStatsAbove implements indexer.Database.
func (bd *BBoltDatabase) DeleteHeadFeeStatsAbove(height int64) error {
	return bd.db.Update(func(tx *bolt.Tx) error {
		return deleteFeeStatsAbove(tx, headFeeBucket, height)
	})
}

var _ indexer.FeeStatsDatabase = (*BBoltDatabase)(nil)

// GetFeeStats implements indexer.FeeStatsStorage.
func (bd *BBoltDatabase) GetFeeStats(height int64) (*indexer.BlockFeeStats, error) {
	var stats *indexer.BlockFeeStats

	err := bd.db.View(func(tx *bolt.Tx) (err error) {
		stats, err = feeStatsAt(tx, height)

		return err
	})
	if err != nil {
		return nil, err
	}

	return stats, nil
}

// GetFeeSnapshot implements indexer.FeeStatsStorage.
func (bd *BBoltDatabase) GetFeeSnapshot(
	feeHeight func(tip indexer.BlockPoint) (int64, error), window uint,
) (*indexer.FeeSnapshot, error) {
	var snap *indexer.FeeSnapshot

	err := bd.db.View(func(tx *bolt.Tx) error {
		tip, err := feeTip(tx)
		if err != nil {
			return err
		}

		if tip == nil {
			return fmt.Errorf("%w: the store has no blocks", indexer.ErrFeeStatsUnavailable)
		}

		last, err := feeHeight(*tip)
		if err != nil {
			return err
		}

		confirmed, err := latestPoint(tx)
		if err != nil {
			return err
		}

		snap = &indexer.FeeSnapshot{Tip: *tip, Confirmed: confirmed}

		n := int64(window) //nolint:gosec // bounded by indexer.MaxFeeWindow

		for i := range n {
			height := last - n + 1 + i

			stats, err := feeStatsAt(tx, height)
			if err != nil {
				return err
			}

			snap.Stats = append(snap.Stats, stats)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return snap, nil
}

// feeStatsAt reads the statistics of the confirmed block or the head block at height. Confirmed
// statistics count only when they are those of the block stored at that height.
func feeStatsAt(tx *bolt.Tx, height int64) (*indexer.BlockFeeStats, error) {
	if data := tx.Bucket(metaBucket).Get(configKey); data != nil {
		var meta indexer.Meta
		if err := json.Unmarshal(data, &meta); err != nil {
			return nil, fmt.Errorf("decode stored config: %w", err)
		}

		if height < meta.StartHeight {
			return nil, fmt.Errorf("%w: fee statistics at height %d, the first indexed block is %d",
				indexer.ErrHeightNotIndexed, height, meta.StartHeight)
		}
	}

	latest, err := latestPoint(tx)
	if err != nil {
		return nil, err
	}

	confirmed := latest != nil && height <= latest.Height

	var data []byte

	if confirmed {
		data = tx.Bucket(confirmedFeeBucket).Get(heightKey(height))
	} else {
		_, data = headFeeEntry(tx, height)
	}

	if data == nil {
		return nil, fmt.Errorf("%w: height %d", indexer.ErrFeeStatsUnavailable, height)
	}

	var stats indexer.BlockFeeStats
	if err := decodeFeeStats(data, &stats); err != nil {
		return nil, err
	}

	if stats.Height != height {
		return nil, fmt.Errorf("%w: row of height %d holds height %d", indexer.ErrFeeStatsUnavailable, height, stats.Height)
	}

	if confirmed {
		block, err := blockAt(tx, height)
		if err != nil {
			return nil, err
		}

		if block.Hash != stats.Hash {
			return nil, fmt.Errorf("%w: statistics of block %s, the confirmed block at %d is %s",
				indexer.ErrFeeStatsUnavailable, stats.Hash, height, block.Hash)
		}
	}

	return &stats, nil
}

// GetFeeTip implements indexer.FeeStatsStorage.
func (bd *BBoltDatabase) GetFeeTip() (*indexer.BlockPoint, error) {
	var tip *indexer.BlockPoint

	err := bd.db.View(func(tx *bolt.Tx) (err error) {
		tip, err = feeTip(tx)

		return err
	})

	return tip, err
}

func feeTip(tx *bolt.Tx) (*indexer.BlockPoint, error) {
	if key, data := tx.Bucket(headFeeBucket).Cursor().Last(); key != nil {
		var stats indexer.BlockFeeStats
		if err := decodeFeeStats(data, &stats); err != nil {
			return nil, err
		}

		point := stats.Point()

		return &point, nil
	}

	// No head row: the newest confirmed block that has validated statistics. A confirmed block
	// without a row (stored before statistics, far below the tip, or after a failure) does not
	// count, as it would understate the lag of the statistics.
	cursor := tx.Bucket(confirmedFeeBucket).Cursor()
	for k, _ := cursor.Last(); k != nil; k, _ = cursor.Prev() {
		stats, err := feeStatsAt(tx, keyHeight(k))
		if err == nil {
			point := stats.Point()

			return &point, nil
		}

		if !errors.Is(err, indexer.ErrFeeStatsUnavailable) && !errors.Is(err, indexer.ErrHeightNotIndexed) {
			return nil, err
		}
	}

	return nil, nil //nolint:nilnil // no statistics at all
}

func decodeFeeStats(data []byte, stats *indexer.BlockFeeStats) error {
	if err := json.Unmarshal(data, stats); err != nil {
		return fmt.Errorf("decode fee statistics: %w", err)
	}

	return nil
}

// headFeeEntry returns the key and value of the head statistics at height, nil when there are none.
// A head key is the height followed by the hash, and at most one entry exists per height.
func headFeeEntry(tx *bolt.Tx, height int64) (key, value []byte) {
	prefix := heightKey(height)
	k, v := tx.Bucket(headFeeBucket).Cursor().Seek(prefix)

	if k == nil || !bytes.HasPrefix(k, prefix) {
		return nil, nil
	}

	return k, v
}

func headFeeKey(stats *indexer.BlockFeeStats) []byte {
	return append(heightKey(stats.Height), hashKey(stats.Hash)...)
}

// putHeadFeeStats stores the statistics, replacing those of another block at the same height.
func putHeadFeeStats(tx *bolt.Tx, stats *indexer.BlockFeeStats) error {
	bucket := tx.Bucket(headFeeBucket)

	if key, _ := headFeeEntry(tx, stats.Height); key != nil {
		if err := bucket.Delete(key); err != nil {
			return fmt.Errorf("head fee statistics delete error: %w", err)
		}
	}

	return put(bucket, headFeeKey(stats), stats)
}

// deleteFeeStatsAbove removes the rows of a fee statistics bucket above height. Both buckets
// start their keys with the height.
func deleteFeeStatsAbove(tx *bolt.Tx, name []byte, height int64) error {
	bucket := tx.Bucket(name)

	var doomed [][]byte

	cursor := bucket.Cursor()
	for k, _ := cursor.Seek(heightKey(height + 1)); k != nil; k, _ = cursor.Next() {
		doomed = append(doomed, bytes.Clone(k))
	}

	for _, key := range doomed {
		if err := bucket.Delete(key); err != nil {
			return fmt.Errorf("fee statistics delete error: %w", err)
		}
	}

	return nil
}

// storeFeeStats writes the fee statistics of a confirmed block update: the confirmed row, the
// removal of the head rows the block confirmed, and the head row of the newest head block.
func storeFeeStats(tx *bolt.Tx, update *indexer.ConfirmedBlockUpdate) error {
	block := update.Block

	if stats := update.FeeStats; stats != nil {
		if stats.Height != block.Height || stats.Hash != block.Hash {
			return fmt.Errorf("%w: fee statistics of %s for block (%d, %s)", indexer.ErrNotContiguous,
				stats.Point(), block.Height, block.Hash)
		}

		if err := put(tx.Bucket(confirmedFeeBucket), heightKey(block.Height), stats); err != nil {
			return err
		}
	}

	if err := pruneConfirmedFeeStats(tx, block.Height, update.FeeStatsRetention); err != nil {
		return err
	}

	headBucket := tx.Bucket(headFeeBucket)
	cursor := headBucket.Cursor()

	var confirmed [][]byte

	for k, _ := cursor.First(); k != nil && keyHeight(k) <= block.Height; k, _ = cursor.Next() {
		confirmed = append(confirmed, bytes.Clone(k))
	}

	for _, key := range confirmed {
		if err := headBucket.Delete(key); err != nil {
			return fmt.Errorf("head fee statistics delete error: %w", err)
		}
	}

	if head := update.HeadFeeStats; head != nil {
		if head.Height <= block.Height {
			return errors.Join(indexer.ErrNotContiguous,
				fmt.Errorf("head fee statistics at height %d, confirmed block %d", head.Height, block.Height))
		}

		return putHeadFeeStats(tx, head)
	}

	return nil
}

// pruneConfirmedFeeStats keeps the confirmed statistics of exactly retention blocks: the block at
// height and the retention-1 below it; older rows are deleted.
func pruneConfirmedFeeStats(tx *bolt.Tx, height int64, retention uint64) error {
	if retention == 0 {
		retention = indexer.DefaultFeeStatsRetention
	}

	bucket := tx.Bucket(confirmedFeeBucket)
	limit := height - int64(retention) + 1

	var doomed [][]byte

	cursor := bucket.Cursor()
	for k, _ := cursor.First(); k != nil && keyHeight(k) < limit; k, _ = cursor.Next() {
		doomed = append(doomed, bytes.Clone(k))
	}

	for _, key := range doomed {
		if err := bucket.Delete(key); err != nil {
			return fmt.Errorf("fee statistics prune error: %w", err)
		}
	}

	return nil
}
