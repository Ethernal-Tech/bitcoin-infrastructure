package indexer_test

import (
	"math"
	"math/rand/v2"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
)

// scoredTx is a transaction of exactly weight weight units (a multiple of 4, at least 244, and not one that needs a script of 253 or 254 bytes) with
// the given fee. It has no witness, so its weight is four times its serialized size, which is 60
// bytes plus the length of the output script.
func scoredTx(t *testing.T, weight, fee int64) provider.BlockTx {
	t.Helper()

	require.Zero(t, weight%4)
	require.GreaterOrEqual(t, weight/4, int64(61))

	prev := freshCoin(fee + 1)

	msg := wire.NewMsgTx(2)
	msg.AddTxIn(wire.NewTxIn(&prev.outpoint, nil, nil))

	// The script length is a 1 byte varint below 253 and a 3 byte one from there on.
	scriptLen := weight/4 - 60
	if scriptLen >= 253 {
		scriptLen -= 2
	}

	msg.AddTxOut(wire.NewTxOut(1, make([]byte, scriptLen)))
	require.EqualValues(t, weight/4, msg.SerializeSize())

	return provider.BlockTx{Tx: msg, Txid: msg.TxHash(), Fee: fee, Prevouts: []*wire.TxOut{prev.out}}
}

func coinbaseTx() provider.BlockTx {
	msg := wire.NewMsgTx(2)
	msg.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&chainhash.Hash{}, wire.MaxPrevOutIndex), []byte{1, 2}, nil))
	msg.AddTxOut(wire.NewTxOut(5_000_000_000, []byte{txscript.OP_TRUE}))

	return provider.BlockTx{Tx: msg, Txid: msg.TxHash(), Coinbase: true}
}

func blockOf(txs ...provider.BlockTx) *provider.Block {
	hash := chainhash.Hash{0xAB}

	return &provider.Block{
		BlockHeader: provider.BlockHeader{Hash: hash, Height: 100},
		Txs:         append([]provider.BlockTx{coinbaseTx()}, txs...),
	}
}

func percentiles(v ...int64) [indexer.NumFeePercentiles]indexer.FeeRateSatPerKvB {
	var out [indexer.NumFeePercentiles]indexer.FeeRateSatPerKvB

	for i, x := range v {
		out[i] = indexer.FeeRateSatPerKvB(x)
	}

	return out
}

func TestComputeBlockFeeStats_GoldenVectors(t *testing.T) {
	t.Parallel()

	// Ten transactions of weight 400 (100 vB) at 1..10 sat/vB. Total weight 4000, so the
	// thresholds are 400, 1000, 2000, 3000 and 3600: each percentile is the first transaction whose
	// cumulative weight reaches it with >=, and 10, 50 and 90 reach it exactly.
	var equalWeights []provider.BlockTx
	for rate := int64(1); rate <= 10; rate++ {
		equalWeights = append(equalWeights, scoredTx(t, 400, rate*100))
	}

	// Different weights. Sorted by rate: (1000, 4000) (2000, 2000) (10000, 400) (20000, 400)
	// (20000, 1200); cumulative 4000 6000 6400 6800 8000 of 8000. Thresholds 800, 2000, 4000, 6000
	// and 7200: the 50th and 75th percentiles sit exactly on a cumulative weight.
	weighted := []provider.BlockTx{
		scoredTx(t, 4000, 1000), // 1 sat/vB
		scoredTx(t, 400, 2000),  // 20 sat/vB
		scoredTx(t, 400, 1000),  // 10 sat/vB
		scoredTx(t, 2000, 1000), // 2 sat/vB
		scoredTx(t, 1200, 6000), // 20 sat/vB
	}

	tests := []struct {
		name        string
		txs         []provider.BlockTx
		txCount     uint32
		totalWeight int64
		want        [indexer.NumFeePercentiles]indexer.FeeRateSatPerKvB
	}{
		{
			name: "ten equal weights at 1..10 sat/vB", txs: equalWeights, txCount: 10, totalWeight: 4000,
			want: percentiles(1000, 3000, 5000, 8000, 9000),
		},
		{
			name: "different weights", txs: weighted, txCount: 5, totalWeight: 8000,
			want: percentiles(1000, 1000, 1000, 2000, 20000),
		},
		{
			// 150 sat / 140 vB = 1.0714 sat/vB: kept as 1071 sat/kvB (rounded down), 1 sat/vB for
			// getblockstats.
			name: "one transaction with a fractional rate", txs: []provider.BlockTx{scoredTx(t, 560, 150)},
			txCount: 1, totalWeight: 560, want: percentiles(1071, 1071, 1071, 1071, 1071),
		},
		{
			name: "no transactions besides the coinbase", txs: nil, txCount: 0, totalWeight: 0,
			want: percentiles(0, 0, 0, 0, 0),
		},
		{
			name: "a free transaction", txs: []provider.BlockTx{scoredTx(t, 400, 0), scoredTx(t, 400, 400)},
			txCount: 2, totalWeight: 800, want: percentiles(0, 0, 0, 4000, 4000),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			block := blockOf(tt.txs...)

			stats, err := indexer.ComputeBlockFeeStats(block)
			require.NoError(t, err)

			require.Equal(t, indexer.BlockPoint{Height: 100, Hash: block.Hash}, stats.Point())
			require.Equal(t, tt.txCount, stats.TxCount)
			require.Equal(t, tt.totalWeight, stats.TotalWeight)
			require.Equal(t, tt.want, stats.FeeRatePercentiles)
			require.Equal(t, tt.want[3], stats.P75())

			// The order of the transactions in the block does not matter.
			shuffled := blockOf(tt.txs...)
			rand.New(rand.NewPCG(1, 2)).Shuffle(len(tt.txs), func(i, j int) {
				shuffled.Txs[i+1], shuffled.Txs[j+1] = shuffled.Txs[j+1], shuffled.Txs[i+1]
			})

			again, err := indexer.ComputeBlockFeeStats(shuffled)
			require.NoError(t, err)
			require.Equal(t, stats, again)
		})
	}
}

func TestFeeRateSatPerKvB_SatPerVByteRoundsDown(t *testing.T) {
	t.Parallel()

	require.EqualValues(t, 1, indexer.FeeRateSatPerKvB(1071).SatPerVByte())
	require.EqualValues(t, 1, indexer.FeeRateSatPerKvB(1999).SatPerVByte())
	require.EqualValues(t, 2, indexer.FeeRateSatPerKvB(2000).SatPerVByte())
	require.EqualValues(t, 0, indexer.FeeRateSatPerKvB(999).SatPerVByte())
}

func TestFeePercentilePoints(t *testing.T) {
	t.Parallel()

	require.Equal(t, [indexer.NumFeePercentiles]int{10, 25, 50, 75, 90}, indexer.FeePercentilePoints())
	require.Equal(t, 75, indexer.FeePercentilePoints()[indexer.FeePercentileP75Index])
}

func TestComputeBlockFeeStats_WeightIncludesWitnessData(t *testing.T) {
	t.Parallel()

	btx := scoredTx(t, 400, 1000) // 100 bytes without witness
	btx.Tx.TxIn[0].Witness = wire.TxWitness{make([]byte, 100)}

	// Segwit marker and flag (2) + item count (1) + item length (1) + item (100) = 104 witness
	// bytes, each one weight unit: 4 * 100 + 104.
	const weight = 504

	stats, err := indexer.ComputeBlockFeeStats(blockOf(btx))
	require.NoError(t, err)
	require.EqualValues(t, weight, stats.TotalWeight)
	require.EqualValues(t, 1000*4000/weight, stats.P75(), "7936 sat/kvB")
}

func TestComputeBlockFeeStats_FailsClosedOnMissingPrevouts(t *testing.T) {
	t.Parallel()

	good := scoredTx(t, 400, 400)

	nilPrevout := scoredTx(t, 400, 400)
	nilPrevout.Prevouts = []*wire.TxOut{nil}

	noPrevouts := scoredTx(t, 400, 400)
	noPrevouts.Prevouts = nil

	for name, bad := range map[string]provider.BlockTx{"nil prevout": nilPrevout, "no prevouts": noPrevouts} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			stats, err := indexer.ComputeBlockFeeStats(blockOf(good, bad))
			require.ErrorIs(t, err, provider.ErrPrevoutsUnavailable)
			require.Nil(t, stats, "no partial statistics")
		})
	}
}

func TestComputeBlockFeeStats_RefusesAFeeThatDoesNotFit(t *testing.T) {
	t.Parallel()

	negative := scoredTx(t, 400, 1)
	negative.Fee = -1

	huge := scoredTx(t, 400, 1)
	huge.Fee = math.MaxInt64

	for name, bad := range map[string]provider.BlockTx{"negative": negative, "overflowing": huge} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := indexer.ComputeBlockFeeStats(blockOf(bad))
			require.ErrorIs(t, err, indexer.ErrInvalidFeeStats)
		})
	}
}

// The largest fee that exists (21 million BTC) at the smallest transaction does not overflow.
func TestComputeBlockFeeStats_LargestFeeKeepsFullPrecision(t *testing.T) {
	t.Parallel()

	const fee = int64(21_000_000) * 100_000_000

	stats, err := indexer.ComputeBlockFeeStats(blockOf(scoredTx(t, 400, fee)))
	require.NoError(t, err)
	require.EqualValues(t, fee*10, stats.P75(), "fee * 4000 / 400")
}
