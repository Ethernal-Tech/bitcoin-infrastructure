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

// GetFeeStats implements indexer.StorageHandler.
func (bd *BBoltDatabase) GetFeeStats(height int64) (*indexer.BlockFeeStats, error) {
	var stats *indexer.BlockFeeStats

	err := bd.db.View(func(tx *bolt.Tx) error {
		if data := tx.Bucket(metaBucket).Get(configKey); data != nil {
			var meta indexer.Meta
			if err := json.Unmarshal(data, &meta); err != nil {
				return fmt.Errorf("decode stored config: %w", err)
			}

			if height < meta.StartHeight {
				return fmt.Errorf("%w: fee statistics at height %d, the first indexed block is %d",
					indexer.ErrHeightNotIndexed, height, meta.StartHeight)
			}
		}

		latest, err := latestPoint(tx)
		if err != nil {
			return err
		}

		var data []byte

		if latest != nil && height <= latest.Height {
			data = tx.Bucket(confirmedFeeBucket).Get(heightKey(height))
		} else {
			_, data = headFeeEntry(tx, height)
		}

		if data == nil {
			return fmt.Errorf("%w: height %d", indexer.ErrFeeStatsUnavailable, height)
		}

		stats = new(indexer.BlockFeeStats)

		return decodeFeeStats(data, stats)
	})
	if err != nil {
		return nil, err
	}

	return stats, nil
}

// GetFeeTip implements indexer.StorageHandler.
func (bd *BBoltDatabase) GetFeeTip() (*indexer.BlockPoint, error) {
	var tip *indexer.BlockPoint

	err := bd.db.View(func(tx *bolt.Tx) error {
		if key, data := tx.Bucket(headFeeBucket).Cursor().Last(); key != nil {
			var stats indexer.BlockFeeStats
			if err := decodeFeeStats(data, &stats); err != nil {
				return err
			}

			point := stats.Point()
			tip = &point

			return nil
		}

		var err error

		tip, err = latestPoint(tx)

		return err
	})

	return tip, err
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
