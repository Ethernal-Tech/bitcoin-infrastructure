package indexer_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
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

// maxRate is a MaxFeeRate for the tests: the config has none by default.
const maxRate = 10_000_000

func TestFeeRateConfig_DefaultsAndValidation(t *testing.T) {
	t.Parallel()

	got := indexer.FeeRateConfig{MaxFeeRate: maxRate}.WithDefaults()
	require.Equal(t, indexer.FeeRateConfig{
		HeightRoundingThreshold: 6, TipOffset: 1, NoBatchPeriodPercent: 0.2, Window: 1, MaxTipLag: 2,
		MinFeeRate: 1000, MaxFeeRate: maxRate,
	}, got)
	require.NoError(t, got.Validate())

	require.Zero(t, indexer.FeeRateConfig{}.WithDefaults().MaxFeeRate, "the maximum is never defaulted")

	keep := indexer.FeeRateConfig{
		HeightRoundingThreshold: 10, TipOffset: 2, NoBatchPeriodPercent: 0.1, Window: 3, MaxTipLag: 4,
		MinFeeRate: 2000, MaxFeeRate: 3000,
	}
	require.Equal(t, keep, keep.WithDefaults(), "set values are kept")

	raw, err := json.Marshal(keep)
	require.NoError(t, err)
	require.JSONEq(t, `{"heightRoundingThreshold":10,"tipOffset":2,"noBatchPeriodPercent":0.1,"window":3,
		"maxTipLag":4,"minFeeRateSatPerKvB":2000,"maxFeeRateSatPerKvB":3000}`, string(raw))

	invalid := map[string]func(c *indexer.FeeRateConfig){
		"zero threshold":      func(c *indexer.FeeRateConfig) { c.HeightRoundingThreshold = 0 },
		"zero offset":         func(c *indexer.FeeRateConfig) { c.TipOffset = 0 },
		"zero percent":        func(c *indexer.FeeRateConfig) { c.NoBatchPeriodPercent = 0 },
		"percent too high":    func(c *indexer.FeeRateConfig) { c.NoBatchPeriodPercent = 0.5 },
		"negative percent":    func(c *indexer.FeeRateConfig) { c.NoBatchPeriodPercent = -0.1 },
		"nan percent":         func(c *indexer.FeeRateConfig) { c.NoBatchPeriodPercent = nan() },
		"zero window":         func(c *indexer.FeeRateConfig) { c.Window = 0 },
		"window too large":    func(c *indexer.FeeRateConfig) { c.Window = indexer.MaxFeeWindow + 1 },
		"zero lag":            func(c *indexer.FeeRateConfig) { c.MaxTipLag = 0 },
		"min not positive":    func(c *indexer.FeeRateConfig) { c.MinFeeRate = -1 },
		"threshold too large": func(c *indexer.FeeRateConfig) { c.HeightRoundingThreshold = indexer.MaxFeeHeightRoundingThreshold + 1 },
		"offset too large":    func(c *indexer.FeeRateConfig) { c.TipOffset = indexer.MaxFeeTipOffset + 1 },
		"lag too large":       func(c *indexer.FeeRateConfig) { c.MaxTipLag = indexer.MaxFeeTipLag + 1 },
		"threshold 1":         func(c *indexer.FeeRateConfig) { c.HeightRoundingThreshold = 1 },
		"threshold 2":         func(c *indexer.FeeRateConfig) { c.HeightRoundingThreshold = 2 },
		"percent truncates to no start block": func(c *indexer.FeeRateConfig) {
			c.HeightRoundingThreshold, c.NoBatchPeriodPercent = 10, 0.05 // floor(0.5) = 0
		},
		"percent leaves no end block": func(c *indexer.FeeRateConfig) {
			c.HeightRoundingThreshold, c.NoBatchPeriodPercent = 10, 0.1 // diff > 9 never happens
		},
		"max not set":       func(c *indexer.FeeRateConfig) { c.MaxFeeRate = 0 },
		"max above ceiling": func(c *indexer.FeeRateConfig) { c.MaxFeeRate = maxRate + 1 },
		"max below the min": func(c *indexer.FeeRateConfig) { c.MinFeeRate, c.MaxFeeRate = 5000, 4000 },
	}

	for name, mutate := range invalid {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			c := got
			mutate(&c)
			require.ErrorIs(t, c.Validate(), indexer.ErrInvalidFeeConfig)
		})
	}

	// NewFeeRateSource fills zero values with the defaults, except the maximum.
	_, err = indexer.NewFeeRateSource(&stubFeeStats{}, &stubChain{}, indexer.FeeRateConfig{})
	require.ErrorIs(t, err, indexer.ErrInvalidFeeConfig, "no maximum")

	_, err = indexer.NewFeeRateSource(&stubFeeStats{}, &stubChain{}, indexer.FeeRateConfig{MaxFeeRate: maxRate + 1})
	require.ErrorIs(t, err, indexer.ErrInvalidFeeConfig, "a maximum above the sanity ceiling")
}

func nan() float64 {
	zero := 0.0

	return zero / zero
}

// stubFeeStats is a FeeStatsStorage over a fixed map; the snapshot is taken as the database does.
type stubFeeStats struct {
	tip       *indexer.BlockPoint
	confirmed *indexer.BlockPoint
	tipErr    error
	stats     map[int64]*indexer.BlockFeeStats
	lowest    int64
	statErr   error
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

func (s *stubFeeStats) GetFeeSnapshot(
	feeHeight func(indexer.BlockPoint) (int64, error), window uint,
) (*indexer.FeeSnapshot, error) {
	if s.tipErr != nil {
		return nil, s.tipErr
	}

	if s.tip == nil {
		return nil, indexer.ErrFeeStatsUnavailable
	}

	last, err := feeHeight(*s.tip)
	if err != nil {
		return nil, err
	}

	snap := &indexer.FeeSnapshot{Tip: *s.tip, Confirmed: s.confirmed}

	for i := range int64(window) {
		st, err := s.GetFeeStats(last - int64(window) + 1 + i)
		if err != nil {
			return nil, err
		}

		snap.Stats = append(snap.Stats, st)
	}

	return snap, nil
}

// stubChain is a FeeChainSource: the node's best chain by height.
type stubChain struct {
	tip    int64
	hashes map[int64]indexer.Hash
}

func (c *stubChain) GetBestBlockHash(context.Context) (indexer.Hash, error) {
	return indexer.Hash{0xEE, byte(c.tip)}, nil
}

func (c *stubChain) GetBlockHeader(_ context.Context, hash indexer.Hash) (provider.BlockHeader, error) {
	return provider.BlockHeader{Hash: hash, Height: c.tip}, nil
}

func (c *stubChain) GetBlockHash(_ context.Context, height int64) (indexer.Hash, error) {
	hash, ok := c.hashes[height]
	if !ok {
		return indexer.Hash{}, provider.ErrNotFound
	}

	return hash, nil
}

func statsAt(height int64, p75 indexer.FeeRateSatPerKvB) *indexer.BlockFeeStats {
	return &indexer.BlockFeeStats{
		Height: height, Hash: indexer.Hash{byte(height)}, FeeRatePercentiles: percentiles(0, 0, 0, int64(p75), 0),
	}
}

// nodeAgreeing is the chain of a node that has the blocks of stats.
func nodeAgreeing(tip int64, stats map[int64]*indexer.BlockFeeStats) *stubChain {
	c := &stubChain{tip: tip, hashes: map[int64]indexer.Hash{}}
	for h := tip - 12; h <= tip; h++ {
		c.hashes[h] = indexer.Hash{} // the tip blocks of the stub storage have the zero hash
	}

	for h, st := range stats {
		c.hashes[h] = st.Hash
	}

	return c
}

func nodeAgreeingTip(tip int64, hash indexer.Hash, stats map[int64]*indexer.BlockFeeStats) *stubChain {
	c := nodeAgreeing(tip, stats)
	c.hashes[tip] = hash

	return c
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

			// Tip 99: rounded to 96, H_fee 95. H_fee is above the confirmed block 90.
			stats := map[int64]*indexer.BlockFeeStats{95: statsAt(95, tt.p75)}
			src, err := indexer.NewFeeRateSource(&stubFeeStats{
				tip: &indexer.BlockPoint{Height: 99, Hash: indexer.Hash{99}}, stats: stats,
				confirmed: &indexer.BlockPoint{Height: 90},
			}, nodeAgreeingTip(99, indexer.Hash{99}, stats), cfg)
			require.NoError(t, err)

			ref, err := src.Reference(t.Context())
			require.NoError(t, err)

			require.Equal(t, &indexer.FeeReference{
				Tip: indexer.BlockPoint{Height: 99, Hash: indexer.Hash{99}}, Height: 95, Hash: indexer.Hash{95},
				Window: []indexer.BlockPoint{{Height: 95, Hash: indexer.Hash{95}}}, RawP75: tt.p75, BaseRate: tt.wantBase, Confirmed: false,
			}, ref)
		})
	}
}

// An empty block, or one with a single cheap transaction, at H_fee gives the minimum rate with the
// default window; a window of 3 ignores it.
func TestFeeRateSource_EmptyAndNearEmptyBlocks(t *testing.T) {
	t.Parallel()

	stats := map[int64]*indexer.BlockFeeStats{
		93: statsAt(93, 8000), 94: statsAt(94, 9000), 95: statsAt(95, 0),
	}
	reader := &stubFeeStats{tip: &indexer.BlockPoint{Height: 99}, stats: stats}

	src, err := indexer.NewFeeRateSource(reader, nodeAgreeing(99, stats), indexer.FeeRateConfig{MaxFeeRate: maxRate})
	require.NoError(t, err)

	ref, err := src.Reference(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 0, ref.RawP75)
	require.EqualValues(t, 1000, ref.BaseRate, "the empty block is raised to MinFeeRate")

	stats[95] = &indexer.BlockFeeStats{Height: 95, Hash: indexer.Hash{95}, TxCount: 1, TotalWeight: 400,
		FeeRatePercentiles: percentiles(1000, 1000, 1000, 1000, 1000)}

	ref, err = src.Reference(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 1000, ref.BaseRate, "one transaction at 1 sat/vB")

	wide, err := indexer.NewFeeRateSource(reader, nodeAgreeing(99, stats),
		indexer.FeeRateConfig{MaxFeeRate: maxRate, Window: 3})
	require.NoError(t, err)

	stats[95] = statsAt(95, 0)

	ref, err = wide.Reference(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 8000, ref.BaseRate, "the median of 8000, 9000 and 0 ignores the empty block")
}

func TestFeeRateSource_WindowMedian(t *testing.T) {
	t.Parallel()

	// H_fee 95. P75 of blocks 91..95.
	p75 := map[int64]indexer.FeeRateSatPerKvB{91: 3000, 92: 4000, 93: 1_000_000, 94: 5000, 95: 2000}
	stats := map[int64]*indexer.BlockFeeStats{}

	for h, v := range p75 {
		stats[h] = statsAt(h, v)
	}

	tests := []struct {
		window uint
		want   indexer.FeeRateSatPerKvB
	}{
		{1, 2000}, // block 95 alone: the current behaviour
		{2, 2000}, // 5000, 2000: the lower median
		{3, 5000}, // 1000000, 5000, 2000 sorted 2000 5000 1000000
		{4, 4000}, // 4000, 1000000, 5000, 2000 -> 2000 4000 5000 1000000: lower median 4000
		{5, 4000}, // 2000 3000 4000 5000 1000000: median 4000
	}

	for _, tt := range tests {
		src, err := indexer.NewFeeRateSource(&stubFeeStats{tip: &indexer.BlockPoint{Height: 99}, stats: stats},
			nodeAgreeing(99, stats),
			indexer.FeeRateConfig{MaxFeeRate: maxRate, Window: tt.window})
		require.NoError(t, err)

		ref, err := src.Reference(t.Context())
		require.NoError(t, err, "window %d", tt.window)
		require.Equal(t, tt.want, ref.RawP75, "window %d", tt.window)
		require.Len(t, ref.Window, int(tt.window))
		require.Equal(t, indexer.BlockPoint{Height: 95, Hash: indexer.Hash{95}}, ref.Window[len(ref.Window)-1])
		require.EqualValues(t, 95, ref.Height)
	}

	// One manipulated block (a miner stuffing its own block) moves a window of 1 and not of 3.
	stats[93] = statsAt(93, 3000)
	stats[95] = statsAt(95, 9_000_000)

	one, err := indexer.NewFeeRateSource(&stubFeeStats{tip: &indexer.BlockPoint{Height: 99}, stats: stats},
		nodeAgreeing(99, stats),
		indexer.FeeRateConfig{MaxFeeRate: maxRate, Window: 1})
	require.NoError(t, err)

	ref, err := one.Reference(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 9_000_000, ref.BaseRate)

	three, err := indexer.NewFeeRateSource(&stubFeeStats{tip: &indexer.BlockPoint{Height: 99}, stats: stats},
		nodeAgreeing(99, stats),
		indexer.FeeRateConfig{MaxFeeRate: maxRate, Window: 3})
	require.NoError(t, err)

	ref, err = three.Reference(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 5000, ref.BaseRate, "the manipulated block is ignored")

	// All blocks of the window must be there.
	delete(stats, 94)

	_, err = three.Reference(t.Context())
	require.ErrorIs(t, err, indexer.ErrFeeStatsUnavailable)

	// The window may not reach below the first block.
	low, err := indexer.NewFeeRateSource(&stubFeeStats{tip: &indexer.BlockPoint{Height: 8}, stats: stats},
		&stubChain{tip: 8},
		indexer.FeeRateConfig{MaxFeeRate: maxRate, Window: 12})
	require.NoError(t, err)

	_, err = low.Reference(t.Context())
	require.ErrorIs(t, err, indexer.ErrFeeHeightNotAvailable)
}

func TestFeeRateSource_ConfirmedFlag(t *testing.T) {
	t.Parallel()

	stats := map[int64]*indexer.BlockFeeStats{95: statsAt(95, 5000)}

	for confirmed, want := range map[int64]bool{94: false, 95: true, 99: true} {
		src, err := indexer.NewFeeRateSource(&stubFeeStats{
			tip: &indexer.BlockPoint{Height: 99}, stats: stats, confirmed: &indexer.BlockPoint{Height: confirmed},
		}, nodeAgreeing(99, stats), indexer.FeeRateConfig{MaxFeeRate: maxRate})
		require.NoError(t, err)

		ref, err := src.Reference(t.Context())
		require.NoError(t, err)
		require.Equal(t, want, ref.Confirmed, "confirmed up to %d", confirmed)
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
		{name: "no blocks yet", reader: &stubFeeStats{}, wantErr: indexer.ErrFeeStatsUnavailable},
		{name: "tip read fails", reader: &stubFeeStats{tipErr: boom}, wantErr: boom},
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
			name:    "reading the statistics fails",
			reader:  &stubFeeStats{tip: &indexer.BlockPoint{Height: 99}, statErr: boom},
			wantErr: boom,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			src, err := indexer.NewFeeRateSource(tt.reader, &stubChain{tip: 99}, indexer.FeeRateConfig{MaxFeeRate: maxRate})
			require.NoError(t, err)

			ref, err := src.Reference(t.Context())
			require.ErrorIs(t, err, tt.wantErr)
			require.Nil(t, ref, "never a default rate")
		})
	}
}

func TestFeeRateSource_ChecksTheNodeChain(t *testing.T) {
	t.Parallel()

	stats := map[int64]*indexer.BlockFeeStats{93: statsAt(93, 3000), 94: statsAt(94, 4000), 95: statsAt(95, 5000)}
	reader := &stubFeeStats{tip: &indexer.BlockPoint{Height: 97}, stats: stats}
	cfg := indexer.FeeRateConfig{MaxFeeRate: maxRate, Window: 3}

	newSource := func(node *stubChain, cfg indexer.FeeRateConfig) *indexer.FeeRateSource {
		src, err := indexer.NewFeeRateSource(reader, node, cfg)
		require.NoError(t, err)

		return src
	}

	// The node is 2 blocks ahead (99): within MaxTipLag, same H_fee.
	ref, err := newSource(nodeAgreeing(99, stats), cfg).Reference(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 4000, ref.BaseRate)

	// A stale tip: the node is 3 blocks ahead (100).
	ref, err = newSource(nodeAgreeing(100, stats), cfg).Reference(t.Context())
	require.ErrorIs(t, err, indexer.ErrFeeTipStale)
	require.Nil(t, ref)

	// A larger lag is accepted when configured.
	cfg.MaxTipLag = 3
	_, err = newSource(nodeAgreeing(100, stats), cfg).Reference(t.Context())
	require.NoError(t, err)

	// The node is behind the indexer: its chain went down in a reorg the indexer has not seen yet.
	for _, nodeTip := range []int64{96, 50} {
		ref, err = newSource(nodeAgreeing(nodeTip, stats), cfg).Reference(t.Context())
		require.ErrorIs(t, err, indexer.ErrFeeTipAhead, "node tip %d, fee tip 97", nodeTip)
		require.Nil(t, ref)
	}

	// The node has another block at one height of the window (any of them, not only H_fee).
	for _, height := range []int64{93, 94, 95} {
		other := nodeAgreeing(99, stats)
		other.hashes[height] = indexer.Hash{0xFF}

		ref, err = newSource(other, cfg).Reference(t.Context())
		require.ErrorIs(t, err, indexer.ErrFeeBlockNotOnNodeChain, "height %d", height)
		require.Nil(t, ref)
	}

	// The fee tip's own block is not the node's: a reorg of the blocks above the window.
	other := nodeAgreeing(99, stats)
	other.hashes[97] = indexer.Hash{0xFF}

	ref, err = newSource(other, cfg).Reference(t.Context())
	require.ErrorIs(t, err, indexer.ErrFeeBlockNotOnNodeChain)
	require.Nil(t, ref)

	// The node does not know the height at all.
	missing := nodeAgreeing(99, stats)
	delete(missing.hashes, 94)

	_, err = newSource(missing, cfg).Reference(t.Context())
	require.ErrorIs(t, err, provider.ErrNotFound)
}

// A lag the config allows must not move the reference block across a rounding boundary: a node tip
// of 96 with the fee tip at 94 would give H_fee 89, while a validator at 97 uses 95.
func TestFeeRateSource_TheNodeTipMustGiveTheSameReferenceHeight(t *testing.T) {
	t.Parallel()

	stats := map[int64]*indexer.BlockFeeStats{89: statsAt(89, 1000), 95: statsAt(95, 5000)}
	cfg := indexer.FeeRateConfig{MaxFeeRate: maxRate, MaxTipLag: 3}

	// The indexer lags at 94 (H_fee 89). Node tip 96 is in the no-batch period: no rate.
	lagging := &stubFeeStats{tip: &indexer.BlockPoint{Height: 94}, stats: stats}

	src, err := indexer.NewFeeRateSource(lagging, nodeAgreeing(96, stats), cfg)
	require.NoError(t, err)

	ref, err := src.Reference(t.Context())
	require.ErrorIs(t, err, indexer.ErrNonActiveFeePeriod)
	require.Nil(t, ref)

	// Node tip 97 is active and gives H_fee 95, not 89: the lagging validator must not sign.
	src, err = indexer.NewFeeRateSource(lagging, nodeAgreeing(97, stats), cfg)
	require.NoError(t, err)

	ref, err = src.Reference(t.Context())
	require.ErrorIs(t, err, indexer.ErrFeeHeightMismatch)
	require.Nil(t, ref)

	// A validator whose indexer is at 97 gets 95.
	current := &stubFeeStats{tip: &indexer.BlockPoint{Height: 97}, stats: stats}

	src, err = indexer.NewFeeRateSource(current, nodeAgreeing(97, stats), cfg)
	require.NoError(t, err)

	ref, err = src.Reference(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 95, ref.Height)
}

func TestFeeRateSource_RequiresTheStatsAndTheChainSource(t *testing.T) {
	t.Parallel()

	cfg := indexer.FeeRateConfig{MaxFeeRate: maxRate}

	_, err := indexer.NewFeeRateSource(&stubFeeStats{}, nil, cfg)
	require.ErrorIs(t, err, indexer.ErrInvalidFeeConfig, "without a chain source the freshness is not checked")

	_, err = indexer.NewFeeRateSource(nil, &stubChain{}, cfg)
	require.ErrorIs(t, err, indexer.ErrInvalidFeeConfig)

	_, err = indexer.NewFeeRateSource(&stubFeeStats{}, &stubChain{}, cfg)
	require.NoError(t, err)
}

// The window of a reference lists every block it was taken from, ascending, ending at H_fee.
func TestFeeRateSource_ReferenceListsTheWholeWindow(t *testing.T) {
	t.Parallel()

	stats := map[int64]*indexer.BlockFeeStats{93: statsAt(93, 1), 94: statsAt(94, 2), 95: statsAt(95, 3)}

	src, err := indexer.NewFeeRateSource(&stubFeeStats{tip: &indexer.BlockPoint{Height: 99}, stats: stats},
		nodeAgreeing(99, stats), indexer.FeeRateConfig{MaxFeeRate: maxRate, Window: 3})
	require.NoError(t, err)

	ref, err := src.Reference(t.Context())
	require.NoError(t, err)
	require.Equal(t, []indexer.BlockPoint{
		{Height: 93, Hash: indexer.Hash{93}}, {Height: 94, Hash: indexer.Hash{94}}, {Height: 95, Hash: indexer.Hash{95}},
	}, ref.Window)
}

// snapshotStub returns a fixed snapshot whatever the window, like a third-party storage might.
type snapshotStub struct {
	stubFeeStats

	snap *indexer.FeeSnapshot
	// skip makes the storage ignore the callback; callTip is the tip it hands the callback instead of
	// the snapshot's.
	skip    bool
	callTip *indexer.BlockPoint
}

func (s *snapshotStub) GetFeeSnapshot(
	feeHeight func(indexer.BlockPoint) (int64, error), _ uint,
) (*indexer.FeeSnapshot, error) {
	if s.skip {
		return s.snap, nil
	}

	tip := s.snap.Tip
	if s.callTip != nil {
		tip = *s.callTip
	}

	if _, err := feeHeight(tip); err != nil {
		return nil, err
	}

	return s.snap, nil
}

func TestFeeRateSource_RefusesASnapshotThatIsNotTheWindow(t *testing.T) {
	t.Parallel()

	tip := indexer.BlockPoint{Height: 99}
	all := map[int64]*indexer.BlockFeeStats{
		93: statsAt(93, 1), 94: statsAt(94, 2), 95: statsAt(95, 3), 96: statsAt(96, 4),
	}

	tests := map[string][]*indexer.BlockFeeStats{
		"empty":                   {},
		"nil":                     nil,
		"too few":                 {all[94], all[95]},
		"too many":                {all[93], all[94], all[95], all[96]},
		"a gap":                   {all[93], all[95], all[95]},
		"not ascending":           {all[95], all[94], all[93]},
		"ends above H_fee":        {all[94], all[95], all[96]},
		"a nil entry":             {all[93], nil, all[95]},
		"not the window's blocks": {statsAt(10, 1), statsAt(11, 1), statsAt(12, 1)},
	}

	for name, stats := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			src, err := indexer.NewFeeRateSource(&snapshotStub{snap: &indexer.FeeSnapshot{Tip: tip, Stats: stats}},
				nodeAgreeing(99, all), indexer.FeeRateConfig{MaxFeeRate: maxRate, Window: 3})
			require.NoError(t, err)

			ref, err := src.Reference(t.Context())
			require.ErrorIs(t, err, indexer.ErrFeeStatsUnavailable)
			require.Nil(t, ref)
		})
	}
}

// The no-batch period must exist at both ends of the window: a threshold and percent that truncate
// to no excluded block would let validators with different tips pick different reference blocks.
func TestFeeRateConfig_NoBatchPeriodMustExistOnBothSides(t *testing.T) {
	t.Parallel()

	tests := []struct {
		threshold uint64
		percent   float64
		ok        bool
	}{
		{6, 0.2, true}, // the default: offsets 1..4 are active
		{10, 0.2, true},
		{144, 0.1, true},
		{3, 0.34, true},  // low 1, high 1: only offset 1 is active
		{4, 0.25, false}, // 4 * 0.75 = 3: the last block is not excluded
		{1, 0.2, false},
		{2, 0.4, false},
		{5, 0.2, false},  // 5 * 0.8 = 4: the last block is not excluded
		{10, 0.1, false}, // 10 * 0.9 = 9
		{10, 0.05, false},
		{100, 0.009, false}, // floor(0.9) = 0 blocks at the start
		{144, 0.49, true},
	}

	for _, tt := range tests {
		cfg := indexer.FeeRateConfig{HeightRoundingThreshold: tt.threshold, NoBatchPeriodPercent: tt.percent, MaxFeeRate: maxRate}

		// The check agrees with the boundary function: a window where nothing is excluded at the
		// start or at the end is rejected, and an accepted one excludes both ends.
		startExcluded := indexer.IsNearRoundingBoundary(int64(tt.threshold), tt.threshold, tt.percent)
		endExcluded := indexer.IsNearRoundingBoundary(int64(2*tt.threshold-1), tt.threshold, tt.percent)

		err := cfg.WithDefaults().Validate()
		if tt.ok {
			require.NoError(t, err, "%d %v", tt.threshold, tt.percent)
			require.True(t, startExcluded && endExcluded, "%d %v", tt.threshold, tt.percent)

			continue
		}

		require.ErrorIs(t, err, indexer.ErrInvalidFeeConfig, "%d %v", tt.threshold, tt.percent)
	}
}

// H_fee is derived again from the tip of the snapshot: a storage that never calls the callback, or
// calls it for another tip, gives no rate even when its blocks look like a valid window.
func TestFeeRateSource_RefusesAStorageThatDidNotDeriveHFeeFromItsTip(t *testing.T) {
	t.Parallel()

	stats := map[int64]*indexer.BlockFeeStats{95: statsAt(95, 5000)}
	valid := &indexer.FeeSnapshot{Tip: indexer.BlockPoint{Height: 99}, Stats: []*indexer.BlockFeeStats{stats[95]}}

	good, err := indexer.NewFeeRateSource(&snapshotStub{snap: valid}, nodeAgreeing(99, stats),
		indexer.FeeRateConfig{MaxFeeRate: maxRate})
	require.NoError(t, err)

	ref, err := good.Reference(t.Context())
	require.NoError(t, err, "the stub is a valid storage when it calls the callback")
	require.EqualValues(t, 5000, ref.BaseRate)

	other := indexer.BlockPoint{Height: 105}

	for name, stub := range map[string]*snapshotStub{
		"callback never called":    {snap: valid, skip: true},
		"callback for another tip": {snap: valid, callTip: &other}, // H_fee 101 against a window at 95
	} {
		src, err := indexer.NewFeeRateSource(stub, nodeAgreeing(99, stats), indexer.FeeRateConfig{MaxFeeRate: maxRate})
		require.NoError(t, err)

		ref, err := src.Reference(t.Context())
		require.ErrorIs(t, err, indexer.ErrFeeStatsUnavailable, name)
		require.Nil(t, ref, name)
	}

	// A snapshot without a tip that is in the no-batch period is refused too.
	near := &indexer.FeeSnapshot{Tip: indexer.BlockPoint{Height: 96}, Stats: valid.Stats}

	src, err := indexer.NewFeeRateSource(&snapshotStub{snap: near, skip: true}, nodeAgreeing(99, stats),
		indexer.FeeRateConfig{MaxFeeRate: maxRate})
	require.NoError(t, err)

	_, err = src.Reference(t.Context())
	require.ErrorIs(t, err, indexer.ErrNonActiveFeePeriod)
}
