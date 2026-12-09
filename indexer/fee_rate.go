package indexer

import (
	"errors"
	"fmt"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
)

const (
	// DefaultFeeHeightRoundingThreshold is the default FeeRateConfig.HeightRoundingThreshold: the
	// tip is rounded down to a multiple of 6 blocks (about an hour), so validators whose tips differ
	// by a block or two still pick the same reference block.
	DefaultFeeHeightRoundingThreshold uint64 = 6
	// DefaultFeeTipOffset is the default FeeRateConfig.TipOffset: the reference block is one below the
	// rounded tip, so a reorg of the newest block does not change it.
	DefaultFeeTipOffset uint64 = 1
	// DefaultNoBatchPeriodPercent is the default FeeRateConfig.NoBatchPeriodPercent.
	DefaultNoBatchPeriodPercent = 0.2
)

var (
	// ErrNonActiveFeePeriod is returned when the tip is too close to a rounding boundary for the
	// validators to agree on the reference block: no fee rate can be given now. Retry on a later tip.
	ErrNonActiveFeePeriod = errors.New("non active fee period")
	// ErrFeeHeightNotAvailable is returned when the reference height cannot be derived from the
	// tip (it would be below the first block).
	ErrFeeHeightNotAvailable = errors.New("fee reference height is not available")
	// ErrInvalidFeeConfig is returned for a fee rate configuration that is refused.
	ErrInvalidFeeConfig = errors.New("invalid fee rate config")
)

// FeeRateConfig configures the deterministic fee rate. Every validator must use the same values.
type FeeRateConfig struct {
	// HeightRoundingThreshold is the multiple the tip is rounded down to. Default
	// DefaultFeeHeightRoundingThreshold.
	HeightRoundingThreshold uint64 `json:"heightRoundingThreshold"`
	// TipOffset is subtracted from the rounded tip: H_fee = roundDown(tip) - TipOffset. At least 1;
	// default DefaultFeeTipOffset.
	TipOffset uint64 `json:"tipOffset"`
	// NoBatchPeriodPercent is the share of the rounding threshold at each end of the window in
	// which no fee rate is given (ErrNonActiveFeePeriod). In [0, 0.5). Default
	// DefaultNoBatchPeriodPercent.
	NoBatchPeriodPercent float64 `json:"noBatchPeriodPercent"`
	// MinFeeRate and MaxFeeRate bound the base rate, in sat/kvB. Defaults: the txbuilder minimum
	// (1 sat/vB) and provider.DefaultMaxFeeRate (10,000 sat/vB).
	MinFeeRate FeeRateSatPerKvB `json:"minFeeRate"`
	MaxFeeRate FeeRateSatPerKvB `json:"maxFeeRate"`
}

// WithDefaults returns the config with the defaults filled in for the unset fields.
func (c FeeRateConfig) WithDefaults() FeeRateConfig {
	if c.HeightRoundingThreshold == 0 {
		c.HeightRoundingThreshold = DefaultFeeHeightRoundingThreshold
	}

	if c.TipOffset == 0 {
		c.TipOffset = DefaultFeeTipOffset
	}

	if c.NoBatchPeriodPercent == 0 {
		c.NoBatchPeriodPercent = DefaultNoBatchPeriodPercent
	}

	if c.MinFeeRate == 0 {
		c.MinFeeRate = FeeRateSatPerKvB(txbuilder.MinFeeRate.SatPerKvB())
	}

	if c.MaxFeeRate == 0 {
		c.MaxFeeRate = FeeRateSatPerKvB(provider.DefaultMaxFeeRate.SatPerKvB())
	}

	return c
}

// Validate checks a config with the defaults applied.
func (c FeeRateConfig) Validate() error {
	switch {
	case c.HeightRoundingThreshold == 0:
		return fmt.Errorf("%w: zero rounding threshold", ErrInvalidFeeConfig)
	case c.TipOffset == 0:
		return fmt.Errorf("%w: the tip offset must be at least 1", ErrInvalidFeeConfig)
	case !(c.NoBatchPeriodPercent >= 0 && c.NoBatchPeriodPercent < 0.5):
		return fmt.Errorf("%w: no batch period percent %v is not in [0, 0.5)", ErrInvalidFeeConfig,
			c.NoBatchPeriodPercent)
	case c.MinFeeRate <= 0:
		return fmt.Errorf("%w: min fee rate %d is not positive", ErrInvalidFeeConfig, c.MinFeeRate)
	case c.MaxFeeRate < c.MinFeeRate:
		return fmt.Errorf("%w: max fee rate %d is below the min %d", ErrInvalidFeeConfig, c.MaxFeeRate, c.MinFeeRate)
	}

	return nil
}

// FeeHeightForTip returns H_fee = roundDown(tip, threshold) - offset. It fails with
// ErrFeeHeightNotAvailable when that is below the genesis block.
func FeeHeightForTip(tip int64, threshold, offset uint64) (int64, error) {
	if tip < 0 || threshold == 0 {
		return 0, fmt.Errorf("%w: tip %d, threshold %d", ErrFeeHeightNotAvailable, tip, threshold)
	}

	rounded := uint64(tip) / threshold * threshold
	if rounded < offset {
		return 0, fmt.Errorf("%w: tip %d rounds to %d, below the offset %d", ErrFeeHeightNotAvailable, tip, rounded, offset)
	}

	return int64(rounded - offset), nil //nolint:gosec // not above the tip
}

// IsNearRoundingBoundary reports whether tip is too close to a boundary of the rounding window of
// threshold blocks, in which validators may disagree on the rounded value: within the first
// floor(threshold * percent) blocks of the window or beyond the last floor(threshold * (1 -
// percent)). It is the rule of getNumberWithRoundingThresholdRoundDown, with the same float
// expressions, so the other chains' no-batch period behaves the same; it decides liveness only,
// never the value of a fee rate.
func IsNearRoundingBoundary(tip int64, threshold uint64, noBatchPeriodPercent float64) bool {
	if tip < 0 || threshold == 0 {
		return true
	}

	diff := uint64(tip) % threshold

	return diff < uint64(float64(threshold)*noBatchPeriodPercent) ||
		diff > uint64(float64(threshold)*(1.0-noBatchPeriodPercent))
}

// ClampFeeRate bounds rate to [min, max].
func ClampFeeRate(rate, minRate, maxRate FeeRateSatPerKvB) FeeRateSatPerKvB {
	return min(max(rate, minRate), maxRate)
}

// FeeReference is the data the batcher signs under: the reference block and the base rate from it.
type FeeReference struct {
	// Tip is the newest block the indexer has fee statistics for.
	Tip BlockPoint
	// Height and Hash identify the reference block H_fee. The batcher must check that Hash is the
	// block at Height in its own best chain: if validators saw different blocks there (a reorg),
	// their signatures differ and no quorum forms, which only costs liveness.
	Height int64
	Hash   Hash
	// P75 is the 75th percentile of the block's fee rate, unclamped.
	P75 FeeRateSatPerKvB
	// BaseRate is P75 clamped to the configured bounds, in sat/kvB.
	BaseRate FeeRateSatPerKvB
}

// FeeRateSource gives the deterministic base fee rate from the fee statistics of the indexer: the
// confirmed and the head view. Two sources over indexers that saw the same chain return the same
// reference whichever height they started at, as the statistics of a block depend on that block
// only.
type FeeRateSource struct {
	stats  FeeStatsReader
	config FeeRateConfig
}

// FeeStatsReader is the part of StorageHandler the fee rate needs.
type FeeStatsReader interface {
	GetFeeStats(height int64) (*BlockFeeStats, error)
	GetFeeTip() (*BlockPoint, error)
}

// NewFeeRateSource validates the config (defaults applied to unset fields) and returns the source.
func NewFeeRateSource(stats FeeStatsReader, config FeeRateConfig) (*FeeRateSource, error) {
	config = config.WithDefaults()
	if err := config.Validate(); err != nil {
		return nil, err
	}

	return &FeeRateSource{stats: stats, config: config}, nil
}

// Config returns the configuration with the defaults applied.
func (s *FeeRateSource) Config() FeeRateConfig {
	return s.config
}

// Reference returns the fee reference of the current tip. It fails closed: with
// ErrNonActiveFeePeriod near a rounding boundary, ErrFeeHeightNotAvailable when the tip is too
// low, ErrHeightNotIndexed when H_fee is below the first indexed block, ErrFeeStatsUnavailable when
// the store has no statistics for H_fee. It never returns a default rate.
func (s *FeeRateSource) Reference() (*FeeReference, error) {
	tip, err := s.stats.GetFeeTip()
	if err != nil {
		return nil, fmt.Errorf("get fee tip: %w", err)
	}

	if tip == nil {
		return nil, fmt.Errorf("%w: the indexer has no blocks yet", ErrFeeStatsUnavailable)
	}

	if IsNearRoundingBoundary(tip.Height, s.config.HeightRoundingThreshold, s.config.NoBatchPeriodPercent) {
		return nil, fmt.Errorf("%w: tip %d", ErrNonActiveFeePeriod, tip.Height)
	}

	height, err := FeeHeightForTip(tip.Height, s.config.HeightRoundingThreshold, s.config.TipOffset)
	if err != nil {
		return nil, err
	}

	return s.referenceAt(*tip, height)
}

// ReferenceAt returns the fee reference of the block at height (H_fee), for a caller that
// derived the height itself.
func (s *FeeRateSource) ReferenceAt(height int64) (*FeeReference, error) {
	tip, err := s.stats.GetFeeTip()
	if err != nil {
		return nil, fmt.Errorf("get fee tip: %w", err)
	}

	if tip == nil {
		return nil, fmt.Errorf("%w: the indexer has no blocks yet", ErrFeeStatsUnavailable)
	}

	return s.referenceAt(*tip, height)
}

func (s *FeeRateSource) referenceAt(tip BlockPoint, height int64) (*FeeReference, error) {
	stats, err := s.stats.GetFeeStats(height)
	if err != nil {
		return nil, fmt.Errorf("fee statistics at height %d: %w", height, err)
	}

	if stats.Height != height {
		return nil, fmt.Errorf("%w: asked for height %d, got %d", ErrFeeStatsUnavailable, height, stats.Height)
	}

	return &FeeReference{
		Tip:      tip,
		Height:   height,
		Hash:     stats.Hash,
		P75:      stats.P75(),
		BaseRate: ClampFeeRate(stats.P75(), s.config.MinFeeRate, s.config.MaxFeeRate),
	}, nil
}
