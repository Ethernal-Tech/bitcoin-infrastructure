package txbuilder

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
)

func TestFeeFor(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		size int
		rate provider.FeeRate
		fee  int64
	}{
		{141, 1, 141},
		{141, 1.2344, 175},    // 174.0504
		{141, 1.2411, 175},    // 174.9951
		{110, 1.1, 121},       // 121.00000000000001 in float64: noise, not charged
		{100, 1.09, 109},      // 109.00000000000001
		{120, 2.075, 249},     // 249.00000000000003
		{110, 1.1000001, 122}, // 121.000011: a real fraction is charged
		{MaxStandardVSize, 10_000, 1_000_000_000},
		{MaxStandardVSize, 21_000_000_001, maxSatoshi + 1}, // above the supply: unpayable
		{1, provider.FeeRate(math.Inf(1)), maxSatoshi + 1},
	} {
		require.Equal(t, tc.fee, feeFor(tc.size, tc.rate), "%d vB at %v sat/vB", tc.size, tc.rate)
	}
}

// TestFeeForNeverDecreasesWithTheRate: a rate at or below the maximum never pays more than the
// maximum would.
func TestFeeForNeverDecreasesWithTheRate(t *testing.T) {
	t.Parallel()

	for size := 1; size <= 1_000; size += 37 {
		prev := int64(0)

		for milli := 1_000; milli <= 3_000; milli++ {
			rate := provider.FeeRate(float64(milli) / 1000)
			fee := feeFor(size, rate)
			require.GreaterOrEqual(t, fee, prev, "%d vB at %v sat/vB", size, rate)
			require.GreaterOrEqual(t, float64(fee)*(1+feeNoise), float64(size)*float64(rate))
			prev = fee
		}
	}
}
