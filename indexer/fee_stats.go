package indexer

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"slices"

	"github.com/btcsuite/btcd/wire/v2"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
)

var (
	// ErrFeeStatsUnavailable is returned when the store holds no fee statistics for a height: the
	// block is above the newest block the indexer has statistics for (a head block that has not
	// been processed yet), or it was stored before the indexer kept statistics. Never replace it
	// by a default rate.
	ErrFeeStatsUnavailable = errors.New("fee statistics are not available for the height")
	// ErrInvalidFeeStats is returned when the fee statistics of a block cannot be computed from the
	// data the node gave (a negative fee, an amount that overflows).
	ErrInvalidFeeStats = errors.New("invalid fee statistics input")
)

// FeeRateSatPerKvB is a fee rate in satoshis per 1000 virtual bytes, an integer so that every
// validator computes the same value. 1 sat/vB is 1000 sat/kvB; bitcoind's getblockstats reports
// sat/vB (the fee divided by the weight, times 4, rounded down), so floor(rate / 1000) of a
// percentile here is the percentile getblockstats reports.
type FeeRateSatPerKvB int64

// SatPerVByte returns the rate in sat/vB, rounded down: the unit and rounding of getblockstats.
func (r FeeRateSatPerKvB) SatPerVByte() int64 {
	return int64(r) / kvbToVB
}

// Percentiles of the fee rate that BlockFeeStats holds, in the order of getblockstats'
// feerate_percentiles.
var feePercentiles = [NumFeePercentiles]int{10, 25, 50, 75, 90}

const (
	// NumFeePercentiles is the number of percentiles a BlockFeeStats holds (10, 25, 50, 75, 90).
	NumFeePercentiles = 5
	// FeePercentileP75Index is the position of the 75th percentile, the one the batch fee uses.
	FeePercentileP75Index = 3

	kvbToVB = 1000
)

// FeePercentilePoints returns the percentiles of FeeRatePercentiles: 10, 25, 50, 75 and 90.
func FeePercentilePoints() [NumFeePercentiles]int {
	return feePercentiles
}

// BlockFeeStats are the fee rate statistics of one block, keyed by height and hash. They are
// used for the fee rate only, never for UTXOs, deposits or batch confirmation.
//
// The percentiles are weight-weighted and follow getblockstats exactly (see ComputeBlockFeeStats).
type BlockFeeStats struct {
	Height int64 `json:"height"`
	Hash   Hash  `json:"hash"`
	// TxCount is the number of transactions without the coinbase.
	TxCount uint32 `json:"txCount"`
	// TotalWeight is the weight of the transactions without the coinbase.
	TotalWeight int64 `json:"totalWeight"`
	// FeeRatePercentiles are the 10th, 25th, 50th, 75th and 90th percentile in sat/kvB. All zero
	// for a block without transactions besides the coinbase, as in getblockstats.
	FeeRatePercentiles [NumFeePercentiles]FeeRateSatPerKvB `json:"feeRatePercentiles"`
}

// P75 returns the 75th percentile of the fee rate in sat/kvB.
func (s *BlockFeeStats) P75() FeeRateSatPerKvB {
	return s.FeeRatePercentiles[FeePercentileP75Index]
}

// Point returns the block point of the statistics.
func (s *BlockFeeStats) Point() BlockPoint {
	return BlockPoint{Height: s.Height, Hash: s.Hash}
}

// txWeight is the weight of the transaction (BIP141): three times the size without the witness
// plus the full size.
func txWeight(tx *wire.MsgTx) int64 {
	return int64(tx.SerializeSizeStripped())*(witnessScaleFactor-1) + int64(tx.SerializeSize())
}

// feeRateSatPerKvB is floor(fee * 4000 / weight): the fee rate of a transaction in sat/kvB. Only
// integer arithmetic is used, with a 128-bit intermediate.
func feeRateSatPerKvB(fee, weight int64) (FeeRateSatPerKvB, error) {
	if fee < 0 || weight <= 0 {
		return 0, fmt.Errorf("%w: fee %d, weight %d", ErrInvalidFeeStats, fee, weight)
	}

	hi, lo := bits.Mul64(uint64(fee), witnessScaleFactor*kvbToVB)
	if hi >= uint64(weight) {
		return 0, fmt.Errorf("%w: fee %d overflows", ErrInvalidFeeStats, fee)
	}

	quo, _ := bits.Div64(hi, lo, uint64(weight))
	if quo > math.MaxInt64 {
		return 0, fmt.Errorf("%w: fee rate of fee %d overflows", ErrInvalidFeeStats, fee)
	}

	return FeeRateSatPerKvB(quo), nil
}

// ComputeBlockFeeStats computes the fee rate percentiles of a block from its transactions and
// their prevouts (getblock verbosity 3).
//
// It reproduces Bitcoin Core's getblockstats (CalculatePercentilesByWeight): the coinbase is
// left out; every other transaction contributes (fee rate, weight) with fee rate = fee * 4 /
// weight; the pairs are sorted ascending; walking them in order and summing the weights, the
// value of the percentile p is the fee rate of the first pair at which the cumulative weight
// reaches p% of the total weight (>=); a block without such transactions gives zeros. Core
// compares with doubles (total * p / 100.0); the comparison here is the exact integer
// equivalent (cumulative * 100 >= total * p), which is the same for every weight that fits a
// block.
//
// Differences from getblockstats, both deliberate: the rate is kept in sat/kvB (fee * 4000 /
// weight, rounded down) instead of sat/vB (fee * 4 / weight, rounded down), so floor(P / 1000)
// equals the value getblockstats reports (the pair that crosses a percentile is in the same
// group of equal sat/vB rates either way). The fee comes from the prevouts the provider already
// checked against the block's outputs.
//
// Trust: the weight comes from transactions that the provider authenticated (Merkle root and BIP141
// witness commitment); the prevout values, and so the fees, are the node's word, like the UTXO
// indexing. Validators must run their own node or a distinct vetted provider; a lying node can
// move the rate only within the configured MinFeeRate and MaxFeeRate.
//
// A non-coinbase transaction whose prevouts are missing makes it fail with
// provider.ErrPrevoutsUnavailable: statistics are never computed from a partial block.
func ComputeBlockFeeStats(block *provider.Block) (*BlockFeeStats, error) {
	type scored struct {
		rate   FeeRateSatPerKvB
		weight int64
	}

	stats := &BlockFeeStats{Height: block.Height, Hash: block.Hash}
	scores := make([]scored, 0, len(block.Txs))

	for i := range block.Txs {
		btx := &block.Txs[i]
		if btx.Coinbase {
			continue
		}

		if len(btx.Prevouts) != len(btx.Tx.TxIn) {
			return nil, fmt.Errorf("block %s: tx %d: %w: %d prevouts for %d inputs", block.Hash, i,
				provider.ErrPrevoutsUnavailable, len(btx.Prevouts), len(btx.Tx.TxIn))
		}

		for j, prevout := range btx.Prevouts {
			if prevout == nil {
				return nil, fmt.Errorf("block %s: tx %d: input %d: %w", block.Hash, i, j, provider.ErrPrevoutsUnavailable)
			}
		}

		weight := txWeight(btx.Tx)

		rate, err := feeRateSatPerKvB(btx.Fee, weight)
		if err != nil {
			return nil, fmt.Errorf("block %s: tx %d: %w", block.Hash, i, err)
		}

		scores = append(scores, scored{rate: rate, weight: weight})
		stats.TotalWeight += weight
	}

	stats.TxCount = uint32(len(scores)) //nolint:gosec // a block holds far fewer than 2^32 transactions

	if len(scores) == 0 {
		return stats, nil
	}

	slices.SortFunc(scores, func(a, b scored) int {
		if c := cmp.Compare(a.rate, b.rate); c != 0 {
			return c
		}

		return cmp.Compare(a.weight, b.weight)
	})

	next := 0

	var cumulative int64

	for _, s := range scores {
		cumulative += s.weight

		for next < NumFeePercentiles && reachesPercentile(cumulative, stats.TotalWeight, feePercentiles[next]) {
			stats.FeeRatePercentiles[next] = s.rate
			next++
		}
	}

	// The last pair always reaches every percentile (cumulative == total), so none is left over.
	return stats, nil
}

// reachesPercentile reports cumulative >= total * percent / 100 in exact integer arithmetic.
func reachesPercentile(cumulative, total int64, percent int) bool {
	return cumulative*100 >= total*int64(percent)
}
