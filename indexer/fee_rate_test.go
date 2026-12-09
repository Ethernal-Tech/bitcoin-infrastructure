package indexer_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
)

func TestFeeHeightForTip(t *testing.T) {
	t.Parallel()

	tests := []struct {
		tip       int64
		threshold uint64
		offset    uint64
		want      int64
		wantErr   bool
	}{
		{tip: 100, threshold: 6, offset: 1, want: 95}, // roundDown(100, 6) = 96
		{tip: 101, threshold: 6, offset: 1, want: 95},
		{tip: 101, threshold: 6, offset: 2, want: 94},
		{tip: 95, threshold: 6, offset: 1, want: 89}, // roundDown = 90
		{tip: 96, threshold: 6, offset: 1, want: 95},
		{tip: 6, threshold: 6, offset: 1, want: 5},
		{tip: 1000, threshold: 1, offset: 1, want: 999},
		{tip: 5, threshold: 6, offset: 1, wantErr: true}, // rounds to 0, below the offset
		{tip: -1, threshold: 6, offset: 1, wantErr: true},
		{tip: 10, threshold: 0, offset: 1, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("tip %d threshold %d offset %d", tt.tip, tt.threshold, tt.offset), func(t *testing.T) {
			t.Parallel()

			got, err := indexer.FeeHeightForTip(tt.tip, tt.threshold, tt.offset)
			if tt.wantErr {
				require.ErrorIs(t, err, indexer.ErrFeeHeightNotAvailable)

				return
			}

			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

// IsNearRoundingBoundary follows getNumberWithRoundingThresholdRoundDown of the other chains:
// threshold 60 and 12.5% give 7 blocks at the start of the window and 52 as the last active one.
func TestIsNearRoundingBoundary(t *testing.T) {
	t.Parallel()

	// Solana test values: (115, 60, 0.125) and (66, 60, 0.125) are inactive, (228, 80, 0.2) too.
	require.True(t, indexer.IsNearRoundingBoundary(115, 60, 0.125))  // 55 > 52
	require.True(t, indexer.IsNearRoundingBoundary(66, 60, 0.125))   // 6 < 7
	require.False(t, indexer.IsNearRoundingBoundary(67, 60, 0.125))  // 7
	require.False(t, indexer.IsNearRoundingBoundary(112, 60, 0.125)) // 52
	require.True(t, indexer.IsNearRoundingBoundary(113, 60, 0.125))  // 53
	require.True(t, indexer.IsNearRoundingBoundary(120, 60, 0.125))  // 0 < 7

	// The default window: threshold 6 and 20% allow offsets 1..4 of the window.
	var active []int64

	for tip := int64(60); tip < 66; tip++ {
		if !indexer.IsNearRoundingBoundary(tip, 6, 0.2) {
			active = append(active, tip)
		}
	}

	require.Equal(t, []int64{61, 62, 63, 64}, active)

	// No excluded period: every tip is active.
	for tip := int64(0); tip < 12; tip++ {
		require.False(t, indexer.IsNearRoundingBoundary(tip, 6, 0))
	}

	require.True(t, indexer.IsNearRoundingBoundary(-1, 6, 0.2))
	require.True(t, indexer.IsNearRoundingBoundary(10, 0, 0.2))
}

func TestClampFeeRate(t *testing.T) {
	t.Parallel()

	require.EqualValues(t, 1000, indexer.ClampFeeRate(0, 1000, 5000), "below the minimum")
	require.EqualValues(t, 1000, indexer.ClampFeeRate(999, 1000, 5000))
	require.EqualValues(t, 1000, indexer.ClampFeeRate(1000, 1000, 5000))
	require.EqualValues(t, 3000, indexer.ClampFeeRate(3000, 1000, 5000))
	require.EqualValues(t, 5000, indexer.ClampFeeRate(5000, 1000, 5000))
	require.EqualValues(t, 5000, indexer.ClampFeeRate(5001, 1000, 5000), "above the maximum")
}

func TestFeeRateConfig_DefaultsAndValidation(t *testing.T) {
	t.Parallel()

	got := indexer.FeeRateConfig{}.WithDefaults()
	require.Equal(t, indexer.FeeRateConfig{
		HeightRoundingThreshold: 6, TipOffset: 1, NoBatchPeriodPercent: 0.2, MinFeeRate: 1000, MaxFeeRate: 10_000_000,
	}, got)
	require.NoError(t, got.Validate())

	keep := indexer.FeeRateConfig{
		HeightRoundingThreshold: 10, TipOffset: 2, NoBatchPeriodPercent: 0.1, MinFeeRate: 2000, MaxFeeRate: 3000,
	}
	require.Equal(t, keep, keep.WithDefaults(), "set values are kept")

	invalid := map[string]func(c *indexer.FeeRateConfig){
		"zero threshold":     func(c *indexer.FeeRateConfig) { c.HeightRoundingThreshold = 0 },
		"zero offset":        func(c *indexer.FeeRateConfig) { c.TipOffset = 0 },
		"percent too high":   func(c *indexer.FeeRateConfig) { c.NoBatchPeriodPercent = 0.5 },
		"negative percent":   func(c *indexer.FeeRateConfig) { c.NoBatchPeriodPercent = -0.1 },
		"nan percent":        func(c *indexer.FeeRateConfig) { c.NoBatchPeriodPercent = nan() },
		"min not positive":   func(c *indexer.FeeRateConfig) { c.MinFeeRate = -1 },
		"max below the min":  func(c *indexer.FeeRateConfig) { c.MaxFeeRate = c.MinFeeRate - 1 },
		"max below default":  func(c *indexer.FeeRateConfig) { c.MaxFeeRate = 500 },
		"max below the min2": func(c *indexer.FeeRateConfig) { c.MinFeeRate, c.MaxFeeRate = 5000, 4000 },
	}

	for name, mutate := range invalid {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			c := got
			mutate(&c)
			require.ErrorIs(t, c.Validate(), indexer.ErrInvalidFeeConfig)

			// NewFeeRateSource fills zero values with the defaults, so these two are valid there.
			if c.HeightRoundingThreshold == 0 || c.TipOffset == 0 {
				return
			}

			_, err := indexer.NewFeeRateSource(&stubFeeStats{}, c)
			require.ErrorIs(t, err, indexer.ErrInvalidFeeConfig)
		})
	}
}

func nan() float64 {
	zero := 0.0

	return zero / zero
}

// stubFeeStats is a FeeStatsReader over a fixed map.
type stubFeeStats struct {
	tip     *indexer.BlockPoint
	tipErr  error
	stats   map[int64]*indexer.BlockFeeStats
	lowest  int64
	statErr error
}

func (s *stubFeeStats) GetFeeTip() (*indexer.BlockPoint, error) { return s.tip, s.tipErr }

func (s *stubFeeStats) GetFeeStats(height int64) (*indexer.BlockFeeStats, error) {
	if s.statErr != nil {
		return nil, s.statErr
	}

	if height < s.lowest {
		return nil, indexer.ErrHeightNotIndexed
	}

	st, ok := s.stats[height]
	if !ok {
		return nil, indexer.ErrFeeStatsUnavailable
	}

	return st, nil
}

func statsAt(height int64, p75 indexer.FeeRateSatPerKvB) *indexer.BlockFeeStats {
	return &indexer.BlockFeeStats{
		Height: height, Hash: indexer.Hash{byte(height)}, FeeRatePercentiles: percentiles(0, 0, 0, int64(p75), 0),
	}
}

func TestFeeRateSource_ReferenceClampsTheP75(t *testing.T) {
	t.Parallel()

	cfg := indexer.FeeRateConfig{MinFeeRate: 2000, MaxFeeRate: 50_000}

	tests := []struct {
		name     string
		p75      indexer.FeeRateSatPerKvB
		wantBase indexer.FeeRateSatPerKvB
	}{
		{"empty block is raised to the minimum", 0, 2000},
		{"below the minimum", 1999, 2000},
		{"at the minimum", 2000, 2000},
		{"inside the bounds", 12_345, 12_345},
		{"at the maximum", 50_000, 50_000},
		{"above the maximum", 50_001, 50_000},
		{"a hostile block is capped", 9_000_000_000, 50_000},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// Tip 99: rounded to 96, H_fee 95.
			src, err := indexer.NewFeeRateSource(&stubFeeStats{
				tip:   &indexer.BlockPoint{Height: 99, Hash: indexer.Hash{99}},
				stats: map[int64]*indexer.BlockFeeStats{95: statsAt(95, tt.p75)},
			}, cfg)
			require.NoError(t, err)

			ref, err := src.Reference()
			require.NoError(t, err)

			require.Equal(t, &indexer.FeeReference{
				Tip: indexer.BlockPoint{Height: 99, Hash: indexer.Hash{99}}, Height: 95, Hash: indexer.Hash{95},
				P75: tt.p75, BaseRate: tt.wantBase,
			}, ref)
		})
	}
}

func TestFeeRateSource_FailsClosed(t *testing.T) {
	t.Parallel()

	boom := errors.New("boom")

	tests := []struct {
		name    string
		reader  *stubFeeStats
		wantErr error
	}{
		{
			name:    "no blocks yet",
			reader:  &stubFeeStats{},
			wantErr: indexer.ErrFeeStatsUnavailable,
		},
		{
			name:    "tip read fails",
			reader:  &stubFeeStats{tipErr: boom},
			wantErr: boom,
		},
		{
			name:    "near the rounding boundary (tip 96 is the first block of the window)",
			reader:  &stubFeeStats{tip: &indexer.BlockPoint{Height: 96}, stats: map[int64]*indexer.BlockFeeStats{95: statsAt(95, 1)}},
			wantErr: indexer.ErrNonActiveFeePeriod,
		},
		{
			name:    "near the rounding boundary (tip 101 is the last block of the window)",
			reader:  &stubFeeStats{tip: &indexer.BlockPoint{Height: 101}, stats: map[int64]*indexer.BlockFeeStats{95: statsAt(95, 1)}},
			wantErr: indexer.ErrNonActiveFeePeriod,
		},
		{
			name:    "the tip is too low for a reference block",
			reader:  &stubFeeStats{tip: &indexer.BlockPoint{Height: 4}},
			wantErr: indexer.ErrFeeHeightNotAvailable,
		},
		{
			name:    "H_fee has no statistics",
			reader:  &stubFeeStats{tip: &indexer.BlockPoint{Height: 99}, stats: map[int64]*indexer.BlockFeeStats{}},
			wantErr: indexer.ErrFeeStatsUnavailable,
		},
		{
			name:    "H_fee is below the first indexed block",
			reader:  &stubFeeStats{tip: &indexer.BlockPoint{Height: 99}, lowest: 96},
			wantErr: indexer.ErrHeightNotIndexed,
		},
		{
			name: "the store answers for another height",
			reader: &stubFeeStats{
				tip: &indexer.BlockPoint{Height: 99}, stats: map[int64]*indexer.BlockFeeStats{95: statsAt(94, 1)},
			},
			wantErr: indexer.ErrFeeStatsUnavailable,
		},
		{
			name:    "reading the statistics fails",
			reader:  &stubFeeStats{tip: &indexer.BlockPoint{Height: 99}, statErr: boom},
			wantErr: boom,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			src, err := indexer.NewFeeRateSource(tt.reader, indexer.FeeRateConfig{})
			require.NoError(t, err)

			ref, err := src.Reference()
			require.ErrorIs(t, err, tt.wantErr)
			require.Nil(t, ref, "never a default rate")
		})
	}
}

// Every tip of one rounding window gives the same reference block, except the tips near its
// boundaries, which give no rate.
func TestFeeRateSource_TipsOfAWindow(t *testing.T) {
	t.Parallel()

	stats := map[int64]*indexer.BlockFeeStats{
		89: statsAt(89, 1000), 95: statsAt(95, 7000), 101: statsAt(101, 9000),
	}

	var heights []int64

	for tip := int64(96); tip <= 101; tip++ {
		src, err := indexer.NewFeeRateSource(&stubFeeStats{tip: &indexer.BlockPoint{Height: tip}, stats: stats},
			indexer.FeeRateConfig{})
		require.NoError(t, err)

		ref, err := src.Reference()
		if err != nil {
			require.ErrorIs(t, err, indexer.ErrNonActiveFeePeriod, "tip %d", tip)

			continue
		}

		heights = append(heights, tip)

		require.EqualValues(t, 95, ref.Height, "tip %d", tip)
		require.EqualValues(t, 7000, ref.BaseRate)
	}

	require.Equal(t, []int64{97, 98, 99, 100}, heights)
}

func TestFeeRateSource_ReferenceAtAndConfig(t *testing.T) {
	t.Parallel()

	reader := &stubFeeStats{
		tip:   &indexer.BlockPoint{Height: 99, Hash: indexer.Hash{99}},
		stats: map[int64]*indexer.BlockFeeStats{90: statsAt(90, 500)},
	}

	src, err := indexer.NewFeeRateSource(reader, indexer.FeeRateConfig{TipOffset: 3})
	require.NoError(t, err)
	require.EqualValues(t, 3, src.Config().TipOffset)
	require.EqualValues(t, indexer.DefaultFeeHeightRoundingThreshold, src.Config().HeightRoundingThreshold)

	ref, err := src.ReferenceAt(90)
	require.NoError(t, err)
	require.EqualValues(t, 500, ref.P75)
	require.EqualValues(t, 1000, ref.BaseRate, "raised to the default minimum")
	require.Equal(t, indexer.Hash{90}, ref.Hash)

	_, err = src.ReferenceAt(91)
	require.ErrorIs(t, err, indexer.ErrFeeStatsUnavailable)

	reader.tip = nil
	_, err = src.ReferenceAt(90)
	require.ErrorIs(t, err, indexer.ErrFeeStatsUnavailable)

	reader.tipErr = errors.New("boom")
	_, err = src.ReferenceAt(90)
	require.ErrorContains(t, err, "boom")
}
