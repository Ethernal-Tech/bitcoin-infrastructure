package bbolt_test

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	indexerbbolt "github.com/Ethernal-Tech/bitcoin-infrastructure/indexer/db/bbolt"
)

// feeStats is the statistics of the block update(height) stores, with the rate marker in P75.
func feeStats(height int64, hash indexer.Hash, p75 indexer.FeeRateSatPerKvB) *indexer.BlockFeeStats {
	return &indexer.BlockFeeStats{
		Height: height, Hash: hash, TxCount: 1, TotalWeight: 400,
		FeeRatePercentiles: [indexer.NumFeePercentiles]indexer.FeeRateSatPerKvB{p75 - 3, p75 - 2, p75 - 1, p75, p75 + 1},
	}
}

func updateWithStats(height int64, p75 indexer.FeeRateSatPerKvB) *indexer.ConfirmedBlockUpdate {
	up := update(height)
	up.FeeStats = feeStats(height, up.Block.Hash, p75)

	return up
}

func TestDatabase_FeeStatsOfConfirmedAndHeadBlocks(t *testing.T) {
	t.Parallel()

	db := openDB(t, filepath.Join(t.TempDir(), "db"))

	tip, err := db.GetFeeTip()
	require.NoError(t, err)
	require.Nil(t, tip, "nothing stored")

	_, err = db.GetFeeStats(5)
	require.ErrorIs(t, err, indexer.ErrFeeStatsUnavailable)

	for height := int64(5); height <= 6; height++ {
		applyOK(t, db, updateWithStats(height, indexer.FeeRateSatPerKvB(1000*height)))
	}

	// Head blocks 7 and 8.
	require.NoError(t, db.SaveHeadFeeStats(feeStats(7, h(8), 7000)))
	require.NoError(t, db.SaveHeadFeeStats(feeStats(8, h(9), 8000)))

	for height, want := range map[int64]indexer.FeeRateSatPerKvB{5: 5000, 6: 6000, 7: 7000, 8: 8000} {
		got, err := db.GetFeeStats(height)
		require.NoError(t, err)
		require.Equal(t, want, got.P75())
		require.Equal(t, height, got.Height)
	}

	tip, err = db.GetFeeTip()
	require.NoError(t, err)
	require.Equal(t, &indexer.BlockPoint{Height: 8, Hash: h(9)}, tip, "the head tip, not the confirmed one")

	_, err = db.GetFeeStats(9)
	require.ErrorIs(t, err, indexer.ErrFeeStatsUnavailable)
}

func TestDatabase_GetFeeStatsBelowTheStartHeightIsNotIndexed(t *testing.T) {
	t.Parallel()

	db := openDB(t, filepath.Join(t.TempDir(), "db"))
	require.NoError(t, db.CheckMeta(indexer.Meta{SchemaVersion: indexer.SchemaVersion, Network: "regtest", StartHeight: 5}))

	_, err := db.GetFeeStats(4)
	require.ErrorIs(t, err, indexer.ErrHeightNotIndexed)

	_, err = db.GetFeeStats(5)
	require.ErrorIs(t, err, indexer.ErrFeeStatsUnavailable, "indexed, but no statistics yet")
}

func TestDatabase_HeadFeeStatsReplaceTheSameHeightAndRollBack(t *testing.T) {
	t.Parallel()

	db := openDB(t, filepath.Join(t.TempDir(), "db"))

	applyOK(t, db, updateWithStats(5, 5000))

	require.NoError(t, db.SaveHeadFeeStats(feeStats(6, h(7), 6000)))
	require.NoError(t, db.SaveHeadFeeStats(feeStats(7, h(8), 7000)))
	require.NoError(t, db.SaveHeadFeeStats(feeStats(7, h(50), 7777)), "another block at the same height")

	got, err := db.GetFeeStats(7)
	require.NoError(t, err)
	require.Equal(t, h(50), got.Hash)
	require.EqualValues(t, 7777, got.P75())

	require.NoError(t, db.DeleteHeadFeeStatsAbove(6))

	_, err = db.GetFeeStats(7)
	require.ErrorIs(t, err, indexer.ErrFeeStatsUnavailable)

	got, err = db.GetFeeStats(6)
	require.NoError(t, err)
	require.EqualValues(t, 6000, got.P75())

	require.NoError(t, db.DeleteHeadFeeStatsAbove(5))

	tip, err := db.GetFeeTip()
	require.NoError(t, err)
	require.Equal(t, &indexer.BlockPoint{Height: 5, Hash: h(6)}, tip, "back to the confirmed tip")

	got, err = db.GetFeeStats(5)
	require.NoError(t, err)
	require.EqualValues(t, 5000, got.P75(), "the confirmed statistics are untouched")
}

func TestDatabase_HeadFeeStatsMustBeAboveTheConfirmedChain(t *testing.T) {
	t.Parallel()

	db := openDB(t, filepath.Join(t.TempDir(), "db"))
	applyOK(t, db, updateWithStats(5, 5000))

	require.ErrorIs(t, db.SaveHeadFeeStats(feeStats(5, h(6), 1)), indexer.ErrNotContiguous)
	require.ErrorIs(t, db.SaveHeadFeeStats(feeStats(3, h(4), 1)), indexer.ErrNotContiguous)
}

func TestDatabase_ConfirmingABlockMovesItsHeadStatsAndStoresTheNewHead(t *testing.T) {
	t.Parallel()

	db := openDB(t, filepath.Join(t.TempDir(), "db"))
	applyOK(t, db, updateWithStats(5, 5000))

	require.NoError(t, db.SaveHeadFeeStats(feeStats(6, h(7), 6000)))
	require.NoError(t, db.SaveHeadFeeStats(feeStats(7, h(8), 7000)))

	up := updateWithStats(6, 6001)
	up.HeadFeeStats = feeStats(8, h(9), 8000)
	applyOK(t, db, up)

	got, err := db.GetFeeStats(6)
	require.NoError(t, err)
	require.EqualValues(t, 6001, got.P75(), "the confirmed row, recomputed from the block")

	got, err = db.GetFeeStats(7)
	require.NoError(t, err)
	require.EqualValues(t, 7000, got.P75(), "head rows above the confirmed block stay")

	got, err = db.GetFeeStats(8)
	require.NoError(t, err)
	require.EqualValues(t, 8000, got.P75())

	// Confirmed block 6's head row is gone: a revert of the head view cannot resurrect it.
	require.NoError(t, db.DeleteHeadFeeStatsAbove(0))

	got, err = db.GetFeeStats(6)
	require.NoError(t, err)
	require.EqualValues(t, 6001, got.P75())
}

func TestDatabase_ApplyRejectsStatsOfAnotherBlockAndANonHeadHead(t *testing.T) {
	t.Parallel()

	db := openDB(t, filepath.Join(t.TempDir(), "db"))

	up := update(5)
	up.FeeStats = feeStats(5, h(99), 1)
	_, err := db.ApplyConfirmedBlock(up)
	require.ErrorIs(t, err, indexer.ErrNotContiguous)

	up = updateWithStats(5, 5000)
	up.HeadFeeStats = feeStats(5, h(6), 1)
	_, err = db.ApplyConfirmedBlock(up)
	require.ErrorIs(t, err, indexer.ErrNotContiguous)

	latest, err := db.GetLatestConfirmedPoint()
	require.NoError(t, err)
	require.Nil(t, latest, "nothing was stored")
}

func TestDatabase_RevertToRemovesConfirmedStatsAboveAndAllHeadStats(t *testing.T) {
	t.Parallel()

	db := openDB(t, filepath.Join(t.TempDir(), "db"))

	for height := int64(5); height <= 8; height++ {
		applyOK(t, db, updateWithStats(height, indexer.FeeRateSatPerKvB(1000*height)))
	}

	require.NoError(t, db.SaveHeadFeeStats(feeStats(9, h(10), 9000)))
	require.NoError(t, db.RevertTo(indexer.BlockPoint{Height: 6, Hash: h(7)}))

	for height := int64(5); height <= 6; height++ {
		_, err := db.GetFeeStats(height)
		require.NoError(t, err)
	}

	for height := int64(7); height <= 9; height++ {
		_, err := db.GetFeeStats(height)
		require.ErrorIs(t, err, indexer.ErrFeeStatsUnavailable, "height %d", height)
	}

	tip, err := db.GetFeeTip()
	require.NoError(t, err)
	require.Equal(t, &indexer.BlockPoint{Height: 6, Hash: h(7)}, tip)
}

// A database written before fee statistics existed has none of the new buckets: opening it adds
// them, keeps every stored block and answers ErrFeeStatsUnavailable for the old blocks.
func TestDatabase_OpensADatabaseWithoutTheFeeStatsBuckets(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "db")

	db, err := indexerbbolt.NewDatabase(path)
	require.NoError(t, err)

	fill(t, db, 5, 7)
	require.NoError(t, db.Close())

	raw, err := bolt.Open(path, 0o600, nil)
	require.NoError(t, err)
	require.NoError(t, raw.Update(func(tx *bolt.Tx) error {
		require.NoError(t, tx.DeleteBucket([]byte("ConfirmedFeeStats")))

		return tx.DeleteBucket([]byte("HeadFeeStats"))
	}))
	require.NoError(t, raw.Close())

	db = openDB(t, path)

	point, err := db.GetLatestConfirmedPoint()
	require.NoError(t, err)
	require.EqualValues(t, 7, point.Height, "the confirmed data survives")

	_, err = db.GetFeeStats(6)
	require.ErrorIs(t, err, indexer.ErrFeeStatsUnavailable)

	applyOK(t, db, updateWithStats(8, 8000))

	got, err := db.GetFeeStats(8)
	require.NoError(t, err)
	require.EqualValues(t, 8000, got.P75())
}

func TestDatabase_ConfirmedFeeStatsOlderThanTheRetentionArePruned(t *testing.T) {
	t.Parallel()

	db := openDB(t, filepath.Join(t.TempDir(), "db"))

	for height := int64(5); height <= 12; height++ {
		up := updateWithStats(height, indexer.FeeRateSatPerKvB(1000*height))
		up.FeeStatsRetention = 3

		applyOK(t, db, up)
	}

	// Retention 3 keeps exactly 3 rows: 10, 11 and 12.
	for height := int64(5); height <= 9; height++ {
		_, err := db.GetFeeStats(height)
		require.ErrorIs(t, err, indexer.ErrFeeStatsUnavailable, "height %d", height)
	}

	for height := int64(10); height <= 12; height++ {
		_, err := db.GetFeeStats(height)
		require.NoError(t, err, "height %d", height)
	}

	// The blocks themselves are kept.
	_, err := db.GetConfirmedBlockByHeight(5)
	require.NoError(t, err)

	// Without a retention the default (2016 blocks) keeps everything here.
	other := openDB(t, filepath.Join(t.TempDir(), "other"))
	fill(t, other, 5, 7)
	applyOK(t, other, updateWithStats(8, 8000))
	require.EqualValues(t, 2016, indexer.DefaultFeeStatsRetention)

	_, err = other.GetFeeStats(8)
	require.NoError(t, err)
}

// Statistics whose hash is not the one of the confirmed block at their height are not served.
func TestDatabase_ConfirmedStatsOfAnotherBlockAreNotServed(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "db")

	db, err := indexerbbolt.NewDatabase(path)
	require.NoError(t, err)

	applyOK(t, db, updateWithStats(5, 5000))
	applyOK(t, db, updateWithStats(6, 6000))
	require.NoError(t, db.Close())

	raw, err := bolt.Open(path, 0o600, nil)
	require.NoError(t, err)
	require.NoError(t, raw.Update(func(tx *bolt.Tx) error {
		other := feeStats(5, h(99), 5000)

		data, err := json.Marshal(other)
		require.NoError(t, err)

		return tx.Bucket([]byte("ConfirmedFeeStats")).Put(heightKeyForTest(5), data)
	}))
	require.NoError(t, raw.Close())

	db = openDB(t, path)

	_, err = db.GetFeeStats(5)
	require.ErrorIs(t, err, indexer.ErrFeeStatsUnavailable)

	_, err = db.GetFeeSnapshot(func(indexer.BlockPoint) (int64, error) { return 6, nil }, 2)
	require.ErrorIs(t, err, indexer.ErrFeeStatsUnavailable)

	got, err := db.GetFeeStats(6)
	require.NoError(t, err)
	require.EqualValues(t, 6000, got.P75())
}

func heightKeyForTest(height int64) []byte {
	key := make([]byte, 8)
	binary.BigEndian.PutUint64(key, uint64(height))

	return key
}

func TestDatabase_FeeSnapshotReadsTipAndWindowTogether(t *testing.T) {
	t.Parallel()

	db := openDB(t, filepath.Join(t.TempDir(), "db"))

	_, err := db.GetFeeSnapshot(func(indexer.BlockPoint) (int64, error) { return 5, nil }, 1)
	require.ErrorIs(t, err, indexer.ErrFeeStatsUnavailable, "an empty store")

	for height := int64(5); height <= 7; height++ {
		applyOK(t, db, updateWithStats(height, indexer.FeeRateSatPerKvB(1000*height)))
	}

	require.NoError(t, db.SaveHeadFeeStats(feeStats(8, h(9), 8000)))
	require.NoError(t, db.SaveHeadFeeStats(feeStats(9, h(10), 9000)))

	var seenTip indexer.BlockPoint

	snap, err := db.GetFeeSnapshot(func(tip indexer.BlockPoint) (int64, error) {
		seenTip = tip

		return tip.Height - 1, nil
	}, 3)
	require.NoError(t, err)

	require.Equal(t, indexer.BlockPoint{Height: 9, Hash: h(10)}, seenTip, "the callback gets the head tip")
	require.Equal(t, seenTip, snap.Tip)
	require.Equal(t, &indexer.BlockPoint{Height: 7, Hash: h(8)}, snap.Confirmed)
	require.Len(t, snap.Stats, 3)

	for i, want := range []int64{6, 7, 8} {
		require.Equal(t, want, snap.Stats[i].Height, "ascending, across the confirmed and the head view")
		require.EqualValues(t, 1000*want, snap.Stats[i].P75())
	}

	boom := errors.New("boom")

	_, err = db.GetFeeSnapshot(func(indexer.BlockPoint) (int64, error) { return 0, boom }, 1)
	require.ErrorIs(t, err, boom)

	_, err = db.GetFeeSnapshot(func(indexer.BlockPoint) (int64, error) { return 9, nil }, 6)
	require.ErrorIs(t, err, indexer.ErrFeeStatsUnavailable, "the window is not complete")
}

// The fee tip is the newest block with validated statistics: a confirmed block without a row does
// not count, or the lag of the statistics would be understated.
func TestDatabase_FeeTipIgnoresConfirmedBlocksWithoutStats(t *testing.T) {
	t.Parallel()

	db := openDB(t, filepath.Join(t.TempDir(), "db"))

	for height := int64(5); height <= 8; height++ {
		applyOK(t, db, updateWithStats(height, indexer.FeeRateSatPerKvB(1000*height)))
	}

	applyOK(t, db, update(9)) // confirmed, no statistics

	tip, err := db.GetFeeTip()
	require.NoError(t, err)
	require.Equal(t, &indexer.BlockPoint{Height: 8, Hash: h(9)}, tip)

	snap, err := db.GetFeeSnapshot(func(tip indexer.BlockPoint) (int64, error) { return tip.Height, nil }, 1)
	require.NoError(t, err)
	require.EqualValues(t, 8, snap.Tip.Height)
	require.EqualValues(t, 9, snap.Confirmed.Height, "the confirmed point is still the latest block")

	// Only blocks without rows: no tip.
	empty := openDB(t, filepath.Join(t.TempDir(), "empty"))
	applyOK(t, empty, update(5))

	tip, err = empty.GetFeeTip()
	require.NoError(t, err)
	require.Nil(t, tip)

	_, err = empty.GetFeeSnapshot(func(tip indexer.BlockPoint) (int64, error) { return tip.Height, nil }, 1)
	require.ErrorIs(t, err, indexer.ErrFeeStatsUnavailable)
}
