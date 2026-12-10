package txbuilder

import (
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
)

// ordered returns UTXOs of the given values whose outpoints are in canonical order.
func ordered(values ...int64) []provider.Utxo {
	out := make([]provider.Utxo, len(values))

	for i, v := range values {
		var h chainhash.Hash

		h[chainhash.HashSize-1] = byte(i + 1) // most significant byte of the displayed id

		out[i] = provider.Utxo{OutPoint: wire.OutPoint{Hash: h}, Value: v, Confirmed: true}
	}

	return out
}

func values(us []provider.Utxo) []int64 {
	out := make([]int64, len(us))
	for i, u := range us {
		out[i] = u.Value
	}

	return out
}

func TestSelectBridgingGreedy(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		utxos     []int64
		need      int64
		maxInputs int
		minInputs int
		minValue  int64
		want      []int64
	}{
		{name: "stops as soon as the sum covers the need", utxos: []int64{10, 20, 30, 40}, need: 25, maxInputs: 10, want: []int64{10, 20}},
		{name: "exact sum", utxos: []int64{10, 20, 30}, need: 30, maxInputs: 10, want: []int64{10, 20}},
		{name: "one input is enough", utxos: []int64{100, 20, 30}, need: 100, maxInputs: 10, want: []int64{100}},
		{
			// at the limit the smallest chosen UTXO is replaced by the next one
			name: "replaces the smallest at the limit", utxos: []int64{1, 2, 3, 50, 60}, need: 110, maxInputs: 2,
			want: []int64{50, 60},
		},
		{
			name: "replacement keeps the largest seen", utxos: []int64{5, 9, 7, 3, 8}, need: 17, maxInputs: 2,
			want: []int64{9, 8},
		},
		{
			name: "equal smallest values", utxos: []int64{4, 4, 4, 30}, need: 34, maxInputs: 2,
			want: []int64{4, 30},
		},
		{name: "padding adds the next UTXOs", utxos: []int64{10, 20, 30, 40, 50}, need: 5, maxInputs: 10, minInputs: 3, want: []int64{10, 20, 30}},
		{name: "padding stops at the limit", utxos: []int64{10, 20, 30, 40, 50}, need: 5, maxInputs: 2, minInputs: 4, want: []int64{10, 20}},
		{name: "padding stops at the supply", utxos: []int64{10, 20}, need: 5, maxInputs: 10, minInputs: 4, want: []int64{10, 20}},
		{name: "padding does not pad a larger selection", utxos: []int64{10, 20, 30}, need: 55, maxInputs: 10, minInputs: 2, want: []int64{10, 20, 30}},
		{name: "uneconomic UTXOs are skipped", utxos: []int64{5, 10, 11, 20}, need: 30, maxInputs: 10, minValue: 10, want: []int64{11, 20}},
		{name: "uneconomic UTXOs are not padding", utxos: []int64{5, 10, 11, 20}, need: 1, maxInputs: 10, minInputs: 4, minValue: 10, want: []int64{11, 20}},
	} {
		got, err := selectBridging(ordered(tc.utxos...), nil, tc.need, tc.maxInputs, tc.minInputs, tc.minValue)
		require.NoError(t, err, tc.name)

		// the result is in outpoint order; values are given in outpoint order, so compare as such
		require.Equal(t, tc.want, values(got), tc.name)
	}
}

func TestSelectBridgingErrors(t *testing.T) {
	t.Parallel()

	// not enough in total
	_, err := selectBridging(ordered(10, 20), nil, 100, 10, 0, 0)
	require.ErrorIs(t, err, ErrInsufficientFunds)

	// enough in total, but not within the limit
	_, err = selectBridging(ordered(10, 20, 30, 40), nil, 100, 2, 0, 0)
	require.ErrorIs(t, err, ErrTooManyInputs)
	require.NotErrorIs(t, err, ErrInsufficientFunds)

	// uneconomic UTXOs do not count toward the total
	_, err = selectBridging(ordered(10, 20, 30), nil, 55, 10, 0, 15)
	require.ErrorIs(t, err, ErrInsufficientFunds)

	// a limit of zero
	_, err = selectBridging(ordered(10), nil, 5, 0, 0, 0)
	require.ErrorIs(t, err, ErrTooManyInputs)

	// more reserved inputs than the limit
	_, err = selectBridging(nil, ordered(10, 20), 5, 1, 0, 0)
	require.ErrorIs(t, err, ErrTooManyInputs)

	// reserved values above the supply
	_, err = selectBridging(nil, ordered(maxSatoshi, 1), 5, 5, 0, 0)
	require.ErrorIs(t, err, ErrInvalidParams)
}

func TestSelectBridgingReserved(t *testing.T) {
	t.Parallel()

	reserved := ordered(7)
	reserved[0].OutPoint.Hash[0] = 0xff // a different outpoint than the general ones

	// a reserved UTXO is spent whatever its value, even one below the economic value
	got, err := selectBridging(ordered(10, 20, 30), reserved, 5, 10, 0, 1_000)
	require.NoError(t, err)
	require.Equal(t, reserved, got)

	// its value counts toward the need, so fewer general UTXOs are taken
	got, err = selectBridging(ordered(10, 20, 30), reserved, 25, 10, 0, 0)
	require.NoError(t, err)
	require.ElementsMatch(t, []int64{7, 10, 20}, values(got))
}

func TestSelectBridgingReservedCountsTowardTheLimit(t *testing.T) {
	t.Parallel()

	reserved := ordered(1_000)
	reserved[0].OutPoint.Hash[0] = 0xff

	utxos := ordered(10, 20, 500, 600)

	// one slot is left: the replacement logic works within it
	got, err := selectBridging(utxos, reserved, 1_550, 2, 0, 0)
	require.NoError(t, err)
	require.ElementsMatch(t, []int64{1_000, 600}, values(got))

	// the result is sorted by outpoint, reserved UTXOs included
	for i := 1; i < len(got); i++ {
		require.LessOrEqual(t, compareOutPoints(got[i-1].OutPoint, got[i].OutPoint), 0)
	}
}

func TestCompareOutPoints(t *testing.T) {
	t.Parallel()

	var low, high chainhash.Hash

	low[chainhash.HashSize-1] = 1 // displayed first: "01000..."
	high[0] = 1                   // displayed last: "...01"

	// the displayed id is the hash reversed, so the last byte is the most significant
	require.Equal(t, low.String() < high.String(), compareOutPoints(wire.OutPoint{Hash: low}, wire.OutPoint{Hash: high}) < 0)
	require.Greater(t, compareOutPoints(wire.OutPoint{Hash: low, Index: 2}, wire.OutPoint{Hash: low, Index: 1}), 0)
	require.Zero(t, compareOutPoints(wire.OutPoint{Hash: low, Index: 1}, wire.OutPoint{Hash: low, Index: 1}))
}

func TestFeeCeil(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		vsize     int
		rate, pct int64
		want      int64
	}{
		{100, 1_000, 100, 100},
		{100, 1_000, 120, 120},
		{101, 1_000, 120, 122},   // 121.2
		{443, 2_000, 120, 1_064}, // 1063.2
		{223, 2_000, 175, 781},   // 780.5
		{1, 1, 100, 1},           // 0.001 sat rounds up
		{10_000, MaxBaseFeeRate, 1000, 1_000_000_000},
	} {
		require.Equal(t, tc.want, feeCeil(tc.vsize, tc.rate, tc.pct), "%d vB at %d sat/kvB x %d%%", tc.vsize, tc.rate, tc.pct)
	}

	require.Equal(t, int64(23), feeAtRate(223, 100)) // 22.3
	require.Equal(t, int64(0), feeAtRate(0, 100))
}
