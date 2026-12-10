package indexer

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/btcsuite/btcd/chainhash/v2"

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
	// DefaultFeeWindow is the default FeeRateConfig.Window: the latest block alone.
	DefaultFeeWindow uint = 1
	// MaxFeeWindow is the largest FeeRateConfig.Window.
	MaxFeeWindow uint = 12
	// MaxFeeHeightRoundingThreshold is the largest FeeRateConfig.HeightRoundingThreshold (a day of
	// blocks).
	MaxFeeHeightRoundingThreshold uint64 = 144
	// MaxFeeTipOffset is the largest FeeRateConfig.TipOffset.
	MaxFeeTipOffset uint64 = 12
	// MaxFeeTipLag is the largest FeeRateConfig.MaxTipLag.
	MaxFeeTipLag uint64 = 12
	// DefaultMaxTipLag is the default FeeRateConfig.MaxTipLag.
	DefaultMaxTipLag uint64 = 2
	// DefaultFeeStatsRetention is the number of confirmed blocks whose fee statistics are kept.
	DefaultFeeStatsRetention uint64 = 2016
)

var (
	// ErrNonActiveFeePeriod is returned when the tip is too close to a rounding boundary for the
	// validators to agree on the reference block: no fee rate can be given now. Retry on a later tip.
	ErrNonActiveFeePeriod = errors.New("non active fee period")
	// ErrFeeHeightNotAvailable is returned when the reference height cannot be derived from the
	// tip (the window would reach below the first block).
	ErrFeeHeightNotAvailable = errors.New("fee reference height is not available")
	// ErrInvalidFeeConfig is returned for a fee rate configuration that is refused.
	ErrInvalidFeeConfig = errors.New("invalid fee rate config")
	// ErrFeeTipStale is returned when the indexer's fee tip is more than MaxTipLag blocks below the
	// node's best block: the indexer lags, and so would the fee rate.
	ErrFeeTipStale = errors.New("fee tip lags behind the node")
	// ErrFeeTipAhead is returned when the indexer's fee tip is above the node's best block: the node's
	// chain went down (a reorg to fewer blocks) and the indexer has not seen it yet.
	ErrFeeTipAhead = errors.New("fee tip is ahead of the node")
	// ErrFeeHeightMismatch is returned when the node's best block gives another H_fee than the fee tip
	// does: a tolerated lag crossed a rounding boundary, so validators at different tips would pick
	// different reference blocks.
	ErrFeeHeightMismatch = errors.New("the node's tip and the fee tip give different reference heights")
	// ErrFeeBlockNotOnNodeChain is returned when the node's block at a window height is not the one
	// the fee statistics were computed from: the statistics are of an orphaned block.
	ErrFeeBlockNotOnNodeChain = errors.New("fee statistics block is not on the node's best chain")
)

// FeeRateConfig configures the deterministic fee rate. Every validator must use the same values.
//
// A zero value of HeightRoundingThreshold, TipOffset, NoBatchPeriodPercent, Window, MaxTipLag and
// MinFeeRate means "use the default" (WithDefaults), so none of them can be set to zero; the
// no-batch period cannot be switched off and the offset is at least 1. MaxFeeRate has no default
// and must be set.
type FeeRateConfig struct {
	// HeightRoundingThreshold is the multiple the tip is rounded down to. Default
	// DefaultFeeHeightRoundingThreshold.
	HeightRoundingThreshold uint64 `json:"heightRoundingThreshold"`
	// TipOffset is subtracted from the rounded tip: H_fee = roundDown(tip) - TipOffset. At least 1;
	// default DefaultFeeTipOffset.
	TipOffset uint64 `json:"tipOffset"`
	// NoBatchPeriodPercent is the share of the rounding threshold at each end of the window in
	// which no fee rate is given (ErrNonActiveFeePeriod). In (0, 0.5). Default
	// DefaultNoBatchPeriodPercent.
	NoBatchPeriodPercent float64 `json:"noBatchPeriodPercent"`
	// Window is the number of blocks H_fee-Window+1 .. H_fee whose P75 the base rate takes the
	// median of (the lower of the two middle values for an even Window). 1 .. MaxFeeWindow; default 1
	// (the block at H_fee alone). A larger window ignores a manipulated or empty block; all of the
	// blocks must be available.
	Window uint `json:"window"`
	// MaxTipLag is the number of blocks the fee tip may be below the node's best block (checked
	// when the source has a chain source). Default DefaultMaxTipLag.
	MaxTipLag uint64 `json:"maxTipLag"`
	// MinFeeRate bounds the base rate from below, in sat/kvB. Default 1000 (1 sat/vB, the txbuilder
	// minimum). A block with no transaction besides the coinbase has P75 0 and is raised to it.
	MinFeeRate FeeRateSatPerKvB `json:"minFeeRateSatPerKvB"`
	// MaxFeeRate bounds the base rate from above, in sat/kvB. There is no default: it is the
	// spending cap and must be chosen. At most provider.DefaultMaxFeeRate (the sanity ceiling).
	MaxFeeRate FeeRateSatPerKvB `json:"maxFeeRateSatPerKvB"`
}

// WithDefaults returns the config with the defaults filled in for the unset fields. MaxFeeRate is
// never defaulted.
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

	if c.Window == 0 {
		c.Window = DefaultFeeWindow
	}

	if c.MaxTipLag == 0 {
		c.MaxTipLag = DefaultMaxTipLag
	}

	if c.MinFeeRate == 0 {
		c.MinFeeRate = FeeRateSatPerKvB(txbuilder.MinFeeRate.SatPerKvB())
	}

	return c
}

// Validate checks a config with the defaults applied.
func (c FeeRateConfig) Validate() error {
	ceiling := FeeRateSatPerKvB(provider.DefaultMaxFeeRate.SatPerKvB())

	switch {
	case c.HeightRoundingThreshold == 0:
		return fmt.Errorf("%w: zero rounding threshold", ErrInvalidFeeConfig)
	case !noBatchPeriodOnBothSides(c.HeightRoundingThreshold, c.NoBatchPeriodPercent):
		return fmt.Errorf("%w: threshold %d with no batch period percent %v leaves no excluded block on both "+
			"ends of the window or no active block", ErrInvalidFeeConfig, c.HeightRoundingThreshold,
			c.NoBatchPeriodPercent)
	case c.HeightRoundingThreshold > MaxFeeHeightRoundingThreshold:
		return fmt.Errorf("%w: rounding threshold %d is above %d", ErrInvalidFeeConfig, c.HeightRoundingThreshold,
			MaxFeeHeightRoundingThreshold)
	case c.TipOffset == 0 || c.TipOffset > MaxFeeTipOffset:
		return fmt.Errorf("%w: the tip offset %d is not in [1, %d]", ErrInvalidFeeConfig, c.TipOffset, MaxFeeTipOffset)
	case c.MaxTipLag > MaxFeeTipLag:
		return fmt.Errorf("%w: max tip lag %d is above %d", ErrInvalidFeeConfig, c.MaxTipLag, MaxFeeTipLag)
	case !(c.NoBatchPeriodPercent > 0 && c.NoBatchPeriodPercent < 0.5):
		return fmt.Errorf("%w: no batch period percent %v is not in (0, 0.5)", ErrInvalidFeeConfig,
			c.NoBatchPeriodPercent)
	case c.Window < 1 || c.Window > MaxFeeWindow:
		return fmt.Errorf("%w: window %d is not in [1, %d]", ErrInvalidFeeConfig, c.Window, MaxFeeWindow)
	case c.MaxTipLag == 0:
		return fmt.Errorf("%w: zero max tip lag", ErrInvalidFeeConfig)
	case c.MinFeeRate <= 0:
		return fmt.Errorf("%w: min fee rate %d is not positive", ErrInvalidFeeConfig, c.MinFeeRate)
	case c.MaxFeeRate <= 0:
		return fmt.Errorf("%w: the max fee rate must be set", ErrInvalidFeeConfig)
	case c.MaxFeeRate > ceiling:
		return fmt.Errorf("%w: max fee rate %d is above the ceiling %d", ErrInvalidFeeConfig, c.MaxFeeRate, ceiling)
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
	low, high := noBatchBounds(threshold, noBatchPeriodPercent)

	return diff < low || diff > high
}

// noBatchBounds returns the first and the last offset in a rounding window at which a rate is
// given: offsets below low or above high are in the no-batch period. It is the arithmetic of
// getNumberWithRoundingThresholdRoundDown.
func noBatchBounds(threshold uint64, noBatchPeriodPercent float64) (low, high uint64) {
	return uint64(float64(threshold) * noBatchPeriodPercent), uint64(float64(threshold) * (1.0 - noBatchPeriodPercent))
}

// noBatchPeriodOnBothSides reports whether the no-batch period is not empty at the start (offset 0)
// and at the end (offset threshold-1) of the window and still leaves an active block in between.
// With a threshold of 1, or a percent that truncates to 0 blocks, the period would vanish and
// validators with different tips could pick different reference blocks.
func noBatchPeriodOnBothSides(threshold uint64, noBatchPeriodPercent float64) bool {
	if threshold < 3 {
		return false
	}

	low, high := noBatchBounds(threshold, noBatchPeriodPercent)

	return low >= 1 && high <= threshold-2 && low <= high
}

// ClampFeeRate bounds rate to [min, max].
func ClampFeeRate(rate, minRate, maxRate FeeRateSatPerKvB) FeeRateSatPerKvB {
	return min(max(rate, minRate), maxRate)
}

// FeeReference is the data the batcher signs under: the reference block and the base rate from it.
type FeeReference struct {
	// Tip is the newest block the indexer has fee statistics for.
	Tip BlockPoint
	// Height and Hash identify the reference block H_fee, the last block of the window. The batcher
	// must check that Hash is the block at Height in its own best chain (Reference does it when the
	// source has a chain source): if validators saw different blocks there (a reorg), their
	// signatures differ and no quorum forms, which only costs liveness.
	Height int64
	Hash   Hash
	// Window lists the blocks the rate is taken from, ascending by height; the last one is H_fee.
	// The batcher must check each of them against its own best chain (Reference does it against the
	// node it was given).
	Window []BlockPoint
	// RawP75 is the median of the window's 75th percentiles before the clamp. Never use it for fees;
	// use BaseRate.
	RawP75 FeeRateSatPerKvB
	// BaseRate is RawP75 clamped to the configured bounds, in sat/kvB.
	BaseRate FeeRateSatPerKvB
	// Confirmed is true when H_fee is at or below the latest confirmed block, so the statistics are
	// from the confirmed view and not from a head block.
	Confirmed bool
}

// FeeChainSource is the node the fee tip is checked against; ChainSource and *provider.BitcoindClient
// satisfy it.
type FeeChainSource interface {
	GetBestBlockHash(ctx context.Context) (chainhash.Hash, error)
	GetBlockHash(ctx context.Context, height int64) (chainhash.Hash, error)
	GetBlockHeader(ctx context.Context, hash chainhash.Hash) (provider.BlockHeader, error)
}

// FeeRateSource gives the deterministic base fee rate from the fee statistics of the indexer: the
// confirmed and the head view. Two sources over indexers whose nodes serve the same chain return the
// same reference whichever height they started at: the statistics of a block depend on that block
// only. The block's transactions and weight are authenticated by the provider (Merkle root and
// witness commitment), but the prevout values, and so the fees, are the word of the validator's own
// node, as the UTXO set is: each validator must run its own node or a distinct vetted provider. A
// lying node can move the rate only within [MinFeeRate, MaxFeeRate], which is what MaxFeeRate is for.
type FeeRateSource struct {
	stats  FeeStatsStorage
	chain  FeeChainSource
	config FeeRateConfig
}

// NewFeeRateSource validates the config (defaults applied to unset fields) and returns the source.
// chain is the node the indexer follows and is required: Reference checks the freshness of the fee
// tip and that every window block is on the node's best chain, so a lagging indexer or one that
// followed another branch cannot give a rate.
func NewFeeRateSource(stats FeeStatsStorage, chain FeeChainSource, config FeeRateConfig) (*FeeRateSource, error) {
	if stats == nil || chain == nil {
		return nil, fmt.Errorf("%w: the fee statistics and the chain source are required", ErrInvalidFeeConfig)
	}

	config = config.WithDefaults()
	if err := config.Validate(); err != nil {
		return nil, err
	}

	return &FeeRateSource{stats: stats, chain: chain, config: config}, nil
}

// Config returns the configuration with the defaults applied.
func (s *FeeRateSource) Config() FeeRateConfig {
	return s.config
}

// Reference returns the fee reference of the current tip, read from one database snapshot. It fails
// closed, never with a default rate: ErrNonActiveFeePeriod near a rounding boundary,
// ErrFeeHeightNotAvailable when the tip is too low, ErrHeightNotIndexed when the window reaches
// below the first indexed block, ErrFeeStatsUnavailable when the store lacks a block of the window,
// ErrFeeTipStale and ErrFeeTipAhead when the fee tip is not within MaxTipLag below the node's best
// block, and ErrFeeBlockNotOnNodeChain.
//
// A block with no transaction besides the coinbase has P75 0 and the base rate is then MinFeeRate:
// an empty or near-empty block at H_fee does not raise the fee (the relayer's boost covers a
// sudden spike). A Window above 1 takes the median and so ignores one such block.
func (s *FeeRateSource) Reference(ctx context.Context) (*FeeReference, error) {
	var (
		called     bool
		feeHeight  int64
		derivedErr error
	)

	snap, err := s.stats.GetFeeSnapshot(func(tip BlockPoint) (int64, error) {
		called = true
		feeHeight, derivedErr = s.feeHeight(tip)

		return feeHeight, derivedErr
	}, s.config.Window)
	if err != nil {
		return nil, err
	}

	if snap == nil {
		return nil, fmt.Errorf("%w: no snapshot", ErrFeeStatsUnavailable)
	}

	// H_fee is derived again from the tip the storage reports: a storage that did not call the
	// callback, or answered for another height, gives no rate.
	want, err := s.feeHeight(snap.Tip)
	if err != nil {
		return nil, err
	}

	if !called || derivedErr != nil || feeHeight != want {
		return nil, fmt.Errorf("%w: the snapshot was not derived from H_fee %d of its tip %s",
			ErrFeeStatsUnavailable, want, snap.Tip)
	}

	if err := s.checkSnapshot(snap, want); err != nil {
		return nil, err
	}

	if err := s.checkNode(ctx, snap); err != nil {
		return nil, err
	}

	last := snap.Stats[len(snap.Stats)-1]
	raw := medianP75(snap.Stats)

	window := make([]BlockPoint, len(snap.Stats))
	for i, st := range snap.Stats {
		window[i] = st.Point()
	}

	return &FeeReference{
		Tip:       snap.Tip,
		Height:    last.Height,
		Hash:      last.Hash,
		Window:    window,
		RawP75:    raw,
		BaseRate:  ClampFeeRate(raw, s.config.MinFeeRate, s.config.MaxFeeRate),
		Confirmed: snap.Confirmed != nil && last.Height <= snap.Confirmed.Height,
	}, nil
}

// checkSnapshot refuses a snapshot that is not the Window blocks ending at feeHeight, ascending
// and without gaps: a storage that returns fewer or other blocks cannot give a rate.
func (s *FeeRateSource) checkSnapshot(snap *FeeSnapshot, feeHeight int64) error {
	if snap == nil || len(snap.Stats) != int(s.config.Window) {
		return fmt.Errorf("%w: the snapshot does not hold the %d blocks of the window", ErrFeeStatsUnavailable,
			s.config.Window)
	}

	first := feeHeight - int64(len(snap.Stats)) + 1

	for i, st := range snap.Stats {
		if st == nil || st.Height != first+int64(i) {
			return fmt.Errorf("%w: the window of the snapshot is not the blocks %d to %d", ErrFeeStatsUnavailable,
				first, feeHeight)
		}
	}

	return nil
}

// feeHeight derives H_fee from the tip and checks the rounding period and the window.
func (s *FeeRateSource) feeHeight(tip BlockPoint) (int64, error) {
	if IsNearRoundingBoundary(tip.Height, s.config.HeightRoundingThreshold, s.config.NoBatchPeriodPercent) {
		return 0, fmt.Errorf("%w: tip %d", ErrNonActiveFeePeriod, tip.Height)
	}

	height, err := FeeHeightForTip(tip.Height, s.config.HeightRoundingThreshold, s.config.TipOffset)
	if err != nil {
		return 0, err
	}

	if height-int64(s.config.Window)+1 < 0 { //nolint:gosec // Window is at most MaxFeeWindow
		return 0, fmt.Errorf("%w: window of %d blocks ending at %d", ErrFeeHeightNotAvailable, s.config.Window, height)
	}

	return height, nil
}

// checkNode compares the snapshot with the node: the fee tip must not lag, and every block of the
// window must be the node's block at its height.
func (s *FeeRateSource) checkNode(ctx context.Context, snap *FeeSnapshot) error {
	best, err := s.chain.GetBestBlockHash(ctx)
	if err != nil {
		return fmt.Errorf("get best block hash: %w", err)
	}

	header, err := s.chain.GetBlockHeader(ctx, best)
	if err != nil {
		return fmt.Errorf("get best block header: %w", err)
	}

	if header.Height < snap.Tip.Height {
		return fmt.Errorf("%w: fee tip %d, node tip %d", ErrFeeTipAhead, snap.Tip.Height, header.Height)
	}

	if lag := header.Height - snap.Tip.Height; uint64(lag) > s.config.MaxTipLag { //nolint:gosec // not negative here
		return fmt.Errorf("%w: fee tip %d, node tip %d, at most %d blocks may lag", ErrFeeTipStale,
			snap.Tip.Height, header.Height, s.config.MaxTipLag)
	}

	// The node's tip must give the same H_fee as the fee tip (and not be in the no-batch period), or a
	// permitted lag could put this validator on another reference block than one that is at the tip.
	nodeFeeHeight, err := s.feeHeight(BlockPoint{Height: header.Height, Hash: best})
	if err != nil {
		return fmt.Errorf("node tip %d: %w", header.Height, err)
	}

	if want := snap.Stats[len(snap.Stats)-1].Height; nodeFeeHeight != want {
		return fmt.Errorf("%w: node tip %d gives %d, fee tip %d gives %d", ErrFeeHeightMismatch,
			header.Height, nodeFeeHeight, snap.Tip.Height, want)
	}

	// The fee tip itself must be the node's block at its height: a reorg of the blocks above the window
	// does not touch the window but is a different chain.
	tipHash, err := s.chain.GetBlockHash(ctx, snap.Tip.Height)
	if err != nil {
		return fmt.Errorf("get block hash at %d: %w", snap.Tip.Height, err)
	}

	if tipHash != snap.Tip.Hash {
		return fmt.Errorf("%w: fee tip %s at height %d, node has %s", ErrFeeBlockNotOnNodeChain, snap.Tip.Hash,
			snap.Tip.Height, tipHash)
	}

	for _, stats := range snap.Stats {
		hash, err := s.chain.GetBlockHash(ctx, stats.Height)
		if err != nil {
			return fmt.Errorf("get block hash at %d: %w", stats.Height, err)
		}

		if hash != stats.Hash {
			return fmt.Errorf("%w: height %d, statistics of %s, node has %s", ErrFeeBlockNotOnNodeChain,
				stats.Height, stats.Hash, hash)
		}
	}

	return nil
}

// medianP75 is the median of the P75 of the blocks: the lower of the two middle values for an even
// count, an integer, so every validator gets the same value.
func medianP75(stats []*BlockFeeStats) FeeRateSatPerKvB {
	values := make([]FeeRateSatPerKvB, len(stats))
	for i, st := range stats {
		values[i] = st.P75()
	}

	slices.Sort(values)

	return values[(len(values)-1)/2]
}
