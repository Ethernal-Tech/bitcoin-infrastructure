package indexer

import (
	"errors"
	"fmt"
	"math"
	"math/bits"
	"slices"
	"sync"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/hashicorp/go-hclog"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
)

const (
	// DefaultConfirmationBlockCount is the confirmation depth used when the config leaves it unset.
	DefaultConfirmationBlockCount = 6
	// MaxConfirmationBlockCount bounds the confirmation depth.
	MaxConfirmationBlockCount = 1000
	// MinMainnetConfirmationBlockCount is the lowest depth accepted on mainnet without
	// AllowLowConfirmationsOnMainnet.
	MinMainnetConfirmationBlockCount = 6
)

// DeepReorgPolicy says what the indexer does when the node's chain replaces a block it has
// already confirmed.
type DeepReorgPolicy string

const (
	// DeepReorgFatal stops the indexer with ErrBlockIndexerFatal (wrapping ErrDeepReorg). It is
	// the default: a deposit may already have been acted on, and an operator has to decide.
	DeepReorgFatal DeepReorgPolicy = "fatal"
	// DeepReorgRevert removes the replaced blocks from the confirmed view (blocks, transactions,
	// UTXO changes and outbox entries), records the removed transactions (GetRevertedTxs) and
	// continues on the new chain. A transaction that had been marked processed and confirms
	// again is not offered to the consumer a second time.
	DeepReorgRevert DeepReorgPolicy = "revert"
)

// BlockIndexerConfig configures a BlockIndexer.
type BlockIndexerConfig struct {
	// Network is the Bitcoin network; it decides how addresses are decoded and encoded.
	Network common.Network `json:"network"`
	// StartHeight is the first block to index when the database is empty. Coins created at the
	// addresses of interest before it are not in the UTXO set, so start at or before the first
	// block that may pay them.
	StartHeight int64 `json:"startHeight"`
	// ConfirmationBlockCount is the depth at which a block becomes confirmed: the tip block has 1
	// confirmation. Default 6.
	ConfirmationBlockCount uint `json:"confirmationBlockCount"`
	// AddressesOfInterest are the addresses whose outputs and spends are tracked: the bridging
	// and the fee addresses. At least one is required.
	AddressesOfInterest []string `json:"addressesOfInterest"`
	// DeepReorgPolicy defaults to DeepReorgFatal.
	DeepReorgPolicy DeepReorgPolicy `json:"deepReorgPolicy"`
	// StartHash, when set, is the hash of the block at StartHeight (the first block to index) in
	// the usual hex form. A node whose block at that height differs stops the indexer with a
	// fatal error. It guards against a node on the wrong chain; it does not verify proof of work.
	StartHash string `json:"startHash,omitempty"`
	// AllowLowConfirmationsOnMainnet permits a ConfirmationBlockCount below 6 on mainnet.
	AllowLowConfirmationsOnMainnet bool `json:"allowLowConfirmationsOnMainnet"`
	// FeeStatsLookback is how far below the node's best block (in blocks) fee statistics are still
	// computed. Blocks further below are not fetched a second time as head blocks and their
	// confirmed statistics are not stored: fee statistics only matter near the tip. At least
	// MinFeeStatsLookback(ConfirmationBlockCount), which covers every fee window, rounding threshold,
	// tip offset and tip lag a FeeRateConfig accepts. Zero means that floor, or DefaultFeeStatsLookback
	// when it is larger.
	FeeStatsLookback uint64 `json:"feeStatsLookback"`
	// FeeStatsRetention is the number of confirmed blocks whose fee statistics are kept; at least
	// FeeStatsLookback. Zero means DefaultFeeStatsRetention, or FeeStatsLookback when it is larger.
	FeeStatsRetention uint64 `json:"feeStatsRetention"`
	// Rune, when set, is a rune whose balances are followed from its etching on (see RuneDatabase,
	// UTXO.Runes and Tx.Runes). It cannot be added to or changed for an existing database.
	Rune *RuneTrackerConfig `json:"rune,omitempty"`
}

// MaxFeeStatsBlocks is the largest BlockIndexerConfig.FeeStatsLookback and FeeStatsRetention (about
// 19 years of blocks); larger values are refused, as they would not fit the signed heights.
const MaxFeeStatsBlocks uint64 = 1_000_000

// DefaultFeeStatsLookback is the default BlockIndexerConfig.FeeStatsLookback for a small
// confirmation depth.
const DefaultFeeStatsLookback uint64 = 200

// MinFeeStatsLookback is the smallest BlockIndexerConfig.FeeStatsLookback that is safe with the given
// confirmation depth: the fee reference block can be as far below the node's tip as the tip lag, the
// rounding threshold, the tip offset and the window together, at their largest accepted values
// (MaxFeeTipLag, MaxFeeHeightRoundingThreshold, MaxFeeTipOffset, MaxFeeWindow), plus the depth.
// FeeRateConfig.Validate refuses values above those maxima, so a FeeRateConfig and a
// BlockIndexerConfig that pass their checks cannot disagree.
func MinFeeStatsLookback(confirmationBlockCount uint) uint64 {
	return uint64(confirmationBlockCount) + uint64(MaxFeeWindow) + MaxFeeHeightRoundingThreshold +
		MaxFeeTipLag + MaxFeeTipOffset
}

// ErrHeadFeeStatsUnavailable is the cause of a non-fatal alert: the fee statistics of a block could
// not be computed. The block is indexed as usual and has no statistics, so the fee rate fails
// closed until a later block has them.
var ErrHeadFeeStatsUnavailable = errors.New("fee statistics of a block are unavailable")

// retryState is the backoff of the statistics of one queued block.
type retryState struct {
	fails int
	due   uint64
}

// maxRetryWait is the longest wait, in roll forwards, between two attempts for a block.
const maxRetryWait = 16

// retryWait is the number of roll forwards to wait after the fails-th failure: 1, 1, 2, 4, 8, 16, 16...
func retryWait(fails int) uint64 {
	if fails <= 2 {
		return 1
	}

	if fails >= 2+bits.Len64(maxRetryWait) { // the shift would reach the cap, or wrap
		return maxRetryWait
	}

	return min(uint64(1)<<(fails-2), maxRetryWait)
}

// BlockIndexer is the BlockSyncerHandler that keeps the confirmed view: it holds the last
// ConfirmationBlockCount-1 blocks in memory as unconfirmed and stores a block once it is
// ConfirmationBlockCount deep. A reorg that stays within the unconfirmed blocks only trims that
// queue; nothing stored changes.
type BlockIndexer struct {
	config  BlockIndexerConfig
	params  *chaincfg.Params
	depth   int
	scripts map[string]struct{}
	rune    *RuneRules // nil when no rune is tracked
	db      Database
	feeDB   FeeStatsDatabase // nil when db keeps no fee statistics
	handler ConfirmedBlockHandler
	logger  hclog.Logger

	mutex sync.Mutex
	// latest is the last confirmed block, or the point before the first block to index when
	// nothing is stored; nil before Reset.
	latest *BlockPoint
	// queue holds the unconfirmed headers, oldest first; each extends the one before.
	queue []BlockHeader
	// headStats holds the statistics computed for the queued blocks, by hash, so that confirming
	// a block does not compute them again.
	headStats map[Hash]*BlockFeeStats
	alert     func(error)
	// alerted holds the queued blocks whose statistics failure was alerted: a repeated pass over the
	// same block does not alert again, so such alerts do not hide the syncer's own.
	alerted map[Hash]struct{}
	// rowStored holds the queued blocks whose head row is in the database; only these are not retried.
	rowStored map[Hash]struct{}
	// retry holds, for the queued blocks whose statistics failed, how often and at which roll forward
	// the next attempt is due; rolls counts the roll forwards.
	retry map[Hash]retryState
	rolls uint64
}

var (
	_ BlockSyncerHandler = (*BlockIndexer)(nil)
	_ AnchorHeighter     = (*BlockIndexer)(nil)
	_ AlertReceiver      = (*BlockIndexer)(nil)
	_ IdleRetrier        = (*BlockIndexer)(nil)
)

// NewBlockIndexer validates the config, checks that the database was filled under the same
// network and addresses, and returns the indexer. handler may be nil.
func NewBlockIndexer(
	config BlockIndexerConfig, db Database, handler ConfirmedBlockHandler, logger hclog.Logger,
) (*BlockIndexer, error) {
	if config.ConfirmationBlockCount == 0 {
		config.ConfirmationBlockCount = DefaultConfirmationBlockCount
	}

	if config.DeepReorgPolicy == "" {
		config.DeepReorgPolicy = DeepReorgFatal
	}

	if config.DeepReorgPolicy != DeepReorgFatal && config.DeepReorgPolicy != DeepReorgRevert {
		return nil, fmt.Errorf("%w: unknown deep reorg policy %q", ErrInvalidConfig, config.DeepReorgPolicy)
	}

	if config.StartHeight < 0 {
		return nil, fmt.Errorf("%w: negative start height", ErrInvalidConfig)
	}

	if config.ConfirmationBlockCount > MaxConfirmationBlockCount {
		return nil, fmt.Errorf("%w: confirmation block count %d is above %d", ErrInvalidConfig,
			config.ConfirmationBlockCount, MaxConfirmationBlockCount)
	}

	if config.Network == common.NetworkMainnet && config.ConfirmationBlockCount < MinMainnetConfirmationBlockCount &&
		!config.AllowLowConfirmationsOnMainnet {
		return nil, fmt.Errorf("%w: %d confirmations are too few for mainnet (minimum %d)", ErrInvalidConfig,
			config.ConfirmationBlockCount, MinMainnetConfirmationBlockCount)
	}

	if config.FeeStatsLookback > MaxFeeStatsBlocks || config.FeeStatsRetention > MaxFeeStatsBlocks {
		return nil, fmt.Errorf("%w: fee stats lookback %d and retention %d must be at most %d", ErrInvalidConfig,
			config.FeeStatsLookback, config.FeeStatsRetention, MaxFeeStatsBlocks)
	}

	floor := MinFeeStatsLookback(config.ConfirmationBlockCount)

	if config.FeeStatsLookback == 0 {
		config.FeeStatsLookback = max(DefaultFeeStatsLookback, floor)
	}

	if config.FeeStatsRetention == 0 {
		config.FeeStatsRetention = max(DefaultFeeStatsRetention, config.FeeStatsLookback)
	}

	if config.FeeStatsLookback < floor {
		return nil, fmt.Errorf("%w: fee stats lookback %d is below %d, what %d confirmations and the largest fee window need",
			ErrInvalidConfig, config.FeeStatsLookback, floor, config.ConfirmationBlockCount)
	}

	if config.FeeStatsRetention < config.FeeStatsLookback {
		return nil, fmt.Errorf("%w: fee stats retention %d is below the lookback %d", ErrInvalidConfig,
			config.FeeStatsRetention, config.FeeStatsLookback)
	}

	if config.StartHash != "" {
		hash, err := chainhash.NewHashFromStr(config.StartHash)
		if err != nil || len(config.StartHash) != chainhash.MaxHashStringSize {
			return nil, fmt.Errorf("%w: start hash is not a 64 digit hex block hash", ErrInvalidConfig)
		}

		config.StartHash = hash.String()
	}

	params, err := config.Network.Params()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}

	if len(config.AddressesOfInterest) == 0 {
		return nil, fmt.Errorf("%w: no addresses of interest", ErrInvalidConfig)
	}

	if logger == nil {
		logger = hclog.NewNullLogger()
	}

	scripts := make(map[string]struct{}, len(config.AddressesOfInterest))

	for _, addr := range config.AddressesOfInterest {
		script, err := wallet.PkScriptFromAddress(addr, config.Network)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
		}

		scripts[string(script)] = struct{}{}
	}

	runeRules, err := newRuneRules(config, scripts, db)
	if err != nil {
		return nil, err
	}

	if err := db.CheckMeta(newMeta(config, scripts, runeRules)); err != nil {
		return nil, err
	}

	feeDB, hasFeeDB := db.(FeeStatsDatabase)
	if !hasFeeDB {
		logger.Warn("The database keeps no fee statistics (it does not implement FeeStatsDatabase): " +
			"the fee rate is not available")
	}

	return &BlockIndexer{
		feeDB:     feeDB,
		headStats: map[Hash]*BlockFeeStats{},
		alerted:   map[Hash]struct{}{},
		rowStored: map[Hash]struct{}{},
		retry:     map[Hash]retryState{},
		config:    config,
		params:    params,
		depth:     int(config.ConfirmationBlockCount),
		scripts:   scripts,
		rune:      runeRules,
		db:        db,
		handler:   handler,
		logger:    logger,
	}, nil
}

func newMeta(config BlockIndexerConfig, scripts map[string]struct{}, runeRules *RuneRules) Meta {
	meta := Meta{
		SchemaVersion: SchemaVersion, Network: config.Network.String(), Scripts: encodeScripts(scripts),
		StartHeight: config.StartHeight, ConfirmationBlockCount: config.ConfirmationBlockCount, StartHash: config.StartHash,
	}

	if runeRules != nil {
		meta.Rune = runeRules.ID.String()
		meta.RuneScripts = encodeScripts(runeRules.BridgingScripts)
	}

	return meta
}

func encodeScripts(scripts map[string]struct{}) []string {
	encoded := make([]string, 0, len(scripts))

	for script := range scripts {
		encoded = append(encoded, fmt.Sprintf("%x", script))
	}

	slices.Sort(encoded)

	return encoded
}

// newRuneRules checks the rune of the config; it returns nil when there is none.
func newRuneRules(config BlockIndexerConfig, scripts map[string]struct{}, db Database) (*RuneRules, error) {
	if config.Rune == nil {
		return nil, nil //nolint:nilnil // no rune is not an error
	}

	id := config.Rune.ID
	if id.Block == 0 || id.Block > math.MaxInt64 {
		return nil, fmt.Errorf("%w: rune id %s", ErrInvalidConfig, id)
	}

	if config.StartHeight > int64(id.Block) {
		return nil, fmt.Errorf("%w: the start height %d is above the etching of the rune %s", ErrInvalidConfig,
			config.StartHeight, id)
	}

	if _, ok := db.(RuneDatabase); !ok {
		return nil, fmt.Errorf("%w: the database cannot track a rune", ErrInvalidConfig)
	}

	if len(config.Rune.BridgingAddresses) == 0 {
		return nil, fmt.Errorf("%w: no bridging addresses for the rune", ErrInvalidConfig)
	}

	rules := &RuneRules{ID: id, BridgingScripts: make(map[string]struct{}, len(config.Rune.BridgingAddresses))}

	for _, addr := range config.Rune.BridgingAddresses {
		script, err := wallet.PkScriptFromAddress(addr, config.Network)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
		}

		if _, ok := scripts[string(script)]; !ok {
			return nil, fmt.Errorf("%w: the bridging address %s of the rune is not an address of interest",
				ErrInvalidConfig, addr)
		}

		rules.BridgingScripts[string(script)] = struct{}{}
	}

	return rules, nil
}

// SetAlertFunc implements AlertReceiver. Call it before the syncer starts.
func (bi *BlockIndexer) SetAlertFunc(alert func(error)) {
	bi.mutex.Lock()
	defer bi.mutex.Unlock()

	bi.alert = alert
}

// Config returns the configuration with the defaults applied.
func (bi *BlockIndexer) Config() BlockIndexerConfig {
	return bi.config
}

// AnchorHeight implements AnchorHeighter: the block before the first block to index.
func (bi *BlockIndexer) AnchorHeight() int64 {
	return bi.config.StartHeight - 1
}

// Reset implements BlockSyncerHandler. It drops the unconfirmed blocks and returns the latest
// confirmed point, so the syncer replays the blocks above it.
func (bi *BlockIndexer) Reset() (BlockPoint, error) {
	bi.mutex.Lock()
	defer bi.mutex.Unlock()

	latest, err := bi.db.GetLatestConfirmedPoint()
	if err != nil {
		return BlockPoint{}, err
	}

	point := BlockPoint{Height: bi.config.StartHeight - 1}
	if latest != nil {
		point = *latest
	}

	// The head statistics of the previous run may belong to a branch the node has left, and the
	// syncer replays every block above the latest confirmed one, which recomputes them.
	if err := bi.dropHeadStatsAbove(point); err != nil {
		return BlockPoint{}, err
	}

	bi.latest = &point
	bi.queue = nil
	bi.pruneStatsCache()

	return point, nil
}

// RollBackward implements BlockSyncerHandler.
func (bi *BlockIndexer) RollBackward(point BlockPoint) error {
	bi.mutex.Lock()
	defer bi.mutex.Unlock()

	if bi.latest == nil {
		return fatal("roll backward before reset")
	}

	// Within the unconfirmed blocks: only the in-memory queue changes.
	if i := slices.IndexFunc(bi.queue, func(h BlockHeader) bool { return h.Point() == point }); i >= 0 {
		bi.logger.Info("Roll backward to an unconfirmed block", "point", point.String())

		if err := bi.dropHeadStatsAbove(point); err != nil {
			return err
		}

		bi.queue = bi.queue[:i+1]
		bi.pruneStatsCache()

		return nil
	}

	if bi.isLatest(point) {
		bi.logger.Info("Roll backward to the latest confirmed block", "point", point.String())

		if err := bi.dropHeadStatsAbove(point); err != nil {
			return err
		}

		if !bi.latest.HashKnown() && point.HashKnown() {
			bi.latest = &point // the anchor's hash is known now, so the next block's parent is checked
		}

		bi.queue = nil
		bi.pruneStatsCache()

		return nil
	}

	// A pinned start hash names the block at StartHeight. A chain that continues from below it
	// replaces that block, so the pin is broken: stop before anything is reverted or re-anchored.
	if bi.config.StartHash != "" && point.Height < bi.config.StartHeight {
		return bi.failDroppingHead(fatal(
			"chain continues from %s, below the start height %d whose block is pinned by the start hash %s",
			point, bi.config.StartHeight, bi.config.StartHash))
	}

	// Nothing is confirmed and the chain changed below the start height: the anchor block itself
	// was replaced. There is nothing to revert, so the indexer starts over from the new anchor.
	if point.Height == bi.latest.Height && point.Height == bi.AnchorHeight() {
		bi.logger.Warn("Reorg below the start height; re-anchoring", "to", point.String(), "was", bi.latest.String())

		if err := bi.dropHeadStatsAbove(point); err != nil {
			return err
		}

		bi.latest = &point
		bi.queue = nil
		bi.pruneStatsCache()

		return nil
	}

	if point.Height > bi.latest.Height {
		return bi.failDroppingHead(fatal("roll backward to %s, a block that is neither confirmed nor queued", point))
	}

	// The new chain replaces a confirmed block. The replacement of the etching may be one that ord does
	// not accept, which is not checked here.
	if bi.rune != nil {
		etching := int64(bi.rune.ID.Block) //nolint:gosec // a rune id is a block height
		if point.Height < etching && etching <= bi.latest.Height {
			return bi.failDroppingHead(errors.Join(ErrBlockIndexerFatal, ErrDeepReorg,
				fmt.Errorf("%w: chain continues from %s, below the rune %s", ErrEtchingReplaced, point, bi.rune.ID)))
		}
	}

	if bi.config.DeepReorgPolicy != DeepReorgRevert {
		return bi.failDroppingHead(errors.Join(ErrBlockIndexerFatal,
			fmt.Errorf("%w: chain continues from %s, below the latest confirmed %s", ErrDeepReorg, point, bi.latest)))
	}

	bi.logger.Warn("Deep reorg: reverting confirmed blocks", "to", point.String(), "latest", bi.latest.String())

	if err := bi.db.RevertTo(point); err != nil {
		return bi.failDroppingHead(errors.Join(ErrBlockIndexerFatal, fmt.Errorf("revert to %s: %w", point, err)))
	}

	bi.latest = &point
	bi.queue = nil
	bi.pruneStatsCache()

	return nil
}

// dropHeadStatsAbove deletes the head fee statistics of the blocks the new chain replaced: the
// ones above point. They are recomputed when the new branch is rolled forward.
func (bi *BlockIndexer) dropHeadStatsAbove(point BlockPoint) error {
	if bi.feeDB == nil {
		return nil
	}

	if err := bi.feeDB.DeleteHeadFeeStatsAbove(point.Height); err != nil {
		return fmt.Errorf("drop head fee statistics above %s: %w", point, err)
	}

	return nil
}

// failDroppingHead returns err (a fatal error of a roll backward) after the head statistics are
// deleted: the chain left them, and an indexer that stops must not go on serving them. The queue
// is cleared in memory for the same reason; the process stops anyway.
func (bi *BlockIndexer) failDroppingHead(err error) error {
	if dropErr := bi.dropHeadStatsAbove(*bi.latest); dropErr != nil {
		return errors.Join(err, dropErr)
	}

	return err
}

// pruneStatsCache forgets the cached statistics of blocks that are not queued any more.
func (bi *BlockIndexer) pruneStatsCache() {
	keep := make(map[Hash]struct{}, len(bi.queue))
	for _, h := range bi.queue {
		keep[h.Hash] = struct{}{}
	}

	for hash := range bi.headStats {
		if _, ok := keep[hash]; !ok {
			delete(bi.headStats, hash)
		}
	}

	for hash := range bi.alerted {
		if _, ok := keep[hash]; !ok {
			delete(bi.alerted, hash)
		}
	}

	for hash := range bi.rowStored {
		if _, ok := keep[hash]; !ok {
			delete(bi.rowStored, hash)
		}
	}

	for hash := range bi.retry {
		if _, ok := keep[hash]; !ok {
			delete(bi.retry, hash)
		}
	}
}

// isLatest compares with the latest confirmed point; the hash of the point before the first
// block to index is unknown, so only the height counts then.
func (bi *BlockIndexer) isLatest(point BlockPoint) bool {
	if !bi.latest.HashKnown() {
		return point.Height == bi.latest.Height
	}

	return point == *bi.latest
}

// RollForward implements BlockSyncerHandler.
func (bi *BlockIndexer) RollForward(header BlockHeader, retriever BlockRetriever) error {
	block, txs, err := bi.rollForward(header, retriever)
	if err != nil {
		return err
	}

	// Called without the lock, so the handler may call back into the indexer.
	if block != nil && bi.handler != nil {
		if err := bi.handler(block, txs); err != nil {
			bi.logger.Error("Confirmed block handler failed", "height", block.Height, "error", err)
		}
	}

	return nil
}

// rollForward returns the block it confirmed and stored, nil when the header only joined the
// unconfirmed queue.
func (bi *BlockIndexer) rollForward(header BlockHeader, retriever BlockRetriever) (*Block, []*Tx, error) {
	bi.mutex.Lock()
	defer bi.mutex.Unlock()

	if bi.latest == nil {
		return nil, nil, fatal("roll forward before reset")
	}

	if err := bi.checkExtends(header); err != nil {
		return nil, nil, err
	}

	bi.rolls++

	bi.retryMissingHeadStats(retriever, bi.depth > 1 && len(bi.queue) >= bi.depth-1)

	// The queue holds depth-1 blocks. With one more the oldest has depth confirmations.
	if len(bi.queue) < bi.depth-1 {
		// A head block: only its fee statistics are kept, nothing else of it is used. A failure
		// leaves the block without a row and does not stop the indexing.
		bi.storeHeadStats(header, retriever)

		bi.queue = append(bi.queue, header)

		return nil, nil, nil
	}

	toConfirm := header

	var head *BlockFeeStats

	if bi.depth > 1 {
		toConfirm = bi.queue[0]
		head = bi.computeHeadStats(header, retriever)
	}

	block, txs, err := bi.confirm(toConfirm, head, retriever)
	if err != nil {
		return nil, nil, err // nothing was stored and nothing changed in memory: the caller may retry
	}

	point := toConfirm.Point()
	bi.latest = &point

	if bi.depth > 1 {
		bi.queue = append(slices.Clone(bi.queue[1:]), header)
	}

	delete(bi.headStats, toConfirm.Hash)
	delete(bi.alerted, toConfirm.Hash)
	delete(bi.rowStored, toConfirm.Hash)
	delete(bi.retry, toConfirm.Hash)

	if head != nil {
		bi.rowStored[header.Hash] = struct{}{} // stored with the confirmed block
		delete(bi.retry, header.Hash)
	}

	return block, txs, nil
}

// checkExtends fails with a fatal error when header does not extend the newest block held, or
// when the first block of a fresh database is not the configured StartHash.
func (bi *BlockIndexer) checkExtends(header BlockHeader) error {
	tail := *bi.latest
	if n := len(bi.queue); n > 0 {
		tail = bi.queue[n-1].Point()
	}

	if header.Height != tail.Height+1 || (tail.HashKnown() && header.PrevHash != tail.Hash) {
		return errors.Join(ErrBlockIndexerFatal, fmt.Errorf("%w: block %s (parent %s) after %s",
			ErrNotContiguous, header.Point(), header.PrevHash, tail))
	}

	if bi.config.StartHash != "" && header.Height == bi.config.StartHeight &&
		header.Hash.String() != bi.config.StartHash {
		return fatal("block %d of the node is %s, the configured start hash is %s",
			header.Height, header.Hash, bi.config.StartHash)
	}

	return nil
}

// fetchBlock gets the block of header and checks it is the block it was asked for.
func fetchBlock(header BlockHeader, retriever BlockRetriever) (*provider.Block, error) {
	block, err := retriever.GetBlock(header)
	if err != nil {
		return nil, fmt.Errorf("get block %s: %w", header.Point(), err)
	}

	if block.Hash != header.Hash || block.Height != header.Height {
		return nil, fmt.Errorf("%w: asked for block %s, got (%d, %s)", provider.ErrInvalidResponse,
			header.Point(), block.Height, block.Hash)
	}

	return block, nil
}

// nearTip reports whether the block at height is close enough to the node's best block to need
// fee statistics. Without a tip hint every block is.
func (bi *BlockIndexer) nearTip(height int64, retriever BlockRetriever) bool {
	hinter, ok := retriever.(TipHinter)
	if !ok {
		return true
	}

	tip := hinter.NodeTipHeight()

	return tip < 0 || tip-height <= int64(bi.config.FeeStatsLookback) //nolint:gosec // beyond int64 is everything
}

// computeHeadStats fetches the block of a head block header and computes its fee statistics. It
// returns nil when no statistics are kept or they cannot be computed (then an alert is raised and
// the block has no row, so the fee rate fails closed). It is called with the lock held.
func (bi *BlockIndexer) computeHeadStats(header BlockHeader, retriever BlockRetriever) *BlockFeeStats {
	if bi.feeDB == nil || !bi.nearTip(header.Height, retriever) {
		return nil
	}

	if cached := bi.headStats[header.Hash]; cached != nil {
		return cached
	}

	block, err := fetchBlock(header, retriever)
	if err == nil {
		var stats *BlockFeeStats

		if stats, err = ComputeBlockFeeStats(block); err == nil {
			bi.headStats[header.Hash] = stats

			return stats
		}
	}

	bi.headStatsFailed(header, err)

	return nil
}

// headStatsFailed logs the failure, alerts once per block and schedules the next attempt.
func (bi *BlockIndexer) headStatsFailed(header BlockHeader, err error) {
	bi.logger.Warn("Fee statistics of a head block are unavailable", "block", header.Point().String(), "error", err)

	state := bi.retry[header.Hash]
	state.fails++
	state.due = bi.rolls + retryWait(state.fails)
	bi.retry[header.Hash] = state

	if _, done := bi.alerted[header.Hash]; bi.alert != nil && !done {
		bi.alerted[header.Hash] = struct{}{}

		bi.alert(fmt.Errorf("%w: %s: %w", ErrHeadFeeStatsUnavailable, header.Point(), err))
	}
}

// RetryMissing implements IdleRetrier: a pass that finds the chain unchanged counts like a roll
// forward for the backoff, and tries again the head blocks (the newest included) that have no row.
func (bi *BlockIndexer) RetryMissing(retriever BlockRetriever) {
	bi.mutex.Lock()
	defer bi.mutex.Unlock()

	if bi.latest == nil {
		return
	}

	bi.rolls++

	bi.retryMissingHeadStats(retriever, false)
}

// retryMissingHeadStats computes again the statistics of the queued blocks that have none (an
// earlier attempt failed), so a transient failure does not leave the head view with a hole until
// the block is confirmed. The block that this call confirms is left out. A block that is still
// failing alerts only once.
func (bi *BlockIndexer) retryMissingHeadStats(retriever BlockRetriever, confirming bool) {
	if bi.feeDB == nil {
		return
	}

	for i, queued := range bi.queue {
		if _, stored := bi.rowStored[queued.Hash]; stored || (confirming && i == 0) {
			continue
		}

		if state, failed := bi.retry[queued.Hash]; failed && state.due > bi.rolls {
			continue // backing off
		}

		bi.storeHeadStats(queued, retriever)
	}
}

// storeHeadStats computes and stores the statistics of a head block that joins the queue.
func (bi *BlockIndexer) storeHeadStats(header BlockHeader, retriever BlockRetriever) {
	stats := bi.computeHeadStats(header, retriever)
	if stats == nil {
		return
	}

	if err := bi.feeDB.SaveHeadFeeStats(stats); err != nil {
		bi.headStatsFailed(header, fmt.Errorf("store the head row: %w", err))

		return
	}

	bi.rowStored[header.Hash] = struct{}{}

	delete(bi.retry, header.Hash)
}

// confirm fetches the block of header, checks it is the block it was asked for and stores it
// with its UTXO changes and fee statistics in one database transaction. head, when not nil, are
// the fee statistics of the newest head block, stored in the same transaction.
func (bi *BlockIndexer) confirm(
	header BlockHeader, head *BlockFeeStats, retriever BlockRetriever,
) (*Block, []*Tx, error) {
	block, err := fetchBlock(header, retriever)
	if err != nil {
		return nil, nil, err
	}

	allTxs, err := NewTxs(block, bi.params)
	if err != nil {
		return nil, nil, err
	}

	update := bi.buildUpdate(header, allTxs)
	update.HeadFeeStats = head
	update.FeeStatsRetention = bi.config.FeeStatsRetention

	if bi.feeDB != nil && bi.nearTip(header.Height, retriever) {
		update.FeeStats = bi.confirmedStats(block)
	}

	relevant, err := bi.db.ApplyConfirmedBlock(update)
	if err != nil {
		if errors.Is(err, ErrNotContiguous) || errors.Is(err, ErrStartHeightTooHigh) || errors.Is(err, ErrInvalidEtching) {
			return nil, nil, errors.Join(ErrBlockIndexerFatal, err)
		}

		return nil, nil, fmt.Errorf("store block %s: %w", header.Point(), err)
	}

	bi.alertMisplacedRunes(relevant)

	return update.Block, relevant, nil
}

// alertMisplacedRunes reports runes at an address of interest that is not a bridging address: the next
// transaction that spends them has to send them to a bridging address.
func (bi *BlockIndexer) alertMisplacedRunes(txs []*Tx) {
	for _, tx := range txs {
		if tx.Runes == nil {
			continue
		}

		for _, out := range tx.Runes.Outputs {
			script := tx.Outputs[out.Vout].PkScript
			if !bi.isOfInterest(script) || bi.rune.isBridging(script) {
				continue
			}

			err := fmt.Errorf("%w: %s of %s at %s:%d", ErrMisplacedRunes, out.Amount, bi.rune.ID, tx.TxID, out.Vout)
			bi.logger.Error("Runes arrived at a wrong address", "error", err)

			if bi.alert != nil {
				bi.alert(err)
			}
		}
	}
}

// confirmedStats returns the fee statistics of a block that is being confirmed: the ones computed
// when it was a head block, or computed from the block just fetched. nil when they cannot be
// computed; the block is stored without them.
func (bi *BlockIndexer) confirmedStats(block *provider.Block) *BlockFeeStats {
	if cached := bi.headStats[block.Hash]; cached != nil {
		return cached
	}

	stats, err := ComputeBlockFeeStats(block)
	if err != nil {
		bi.logger.Warn("Fee statistics of a confirmed block are unavailable", "block", block.Height, "error", err)

		if bi.alert != nil {
			bi.alert(fmt.Errorf("%w: block %d: %w", ErrHeadFeeStatsUnavailable, block.Height, err))
		}

		return nil
	}

	return stats
}

// buildUpdate lists the outputs of the block at the addresses of interest. Outputs come from the
// transactions, which the Merkle root commits to. Which transactions spend our outputs is left to
// the database, which knows its own UTXO set: the prevout scripts the node reports are not used.
func (bi *BlockIndexer) buildUpdate(header BlockHeader, allTxs []*Tx) *ConfirmedBlockUpdate {
	update := &ConfirmedBlockUpdate{
		Block: &Block{
			Height: header.Height, Hash: header.Hash, PrevHash: header.PrevHash, Time: header.Time,
			TxCount: uint32(len(allTxs)), //nolint:gosec // block sizes fit uint32
		},
		Txs:  allTxs,
		Rune: bi.rune,
	}

	for _, tx := range allTxs {
		for _, in := range tx.Inputs {
			if in.Prevout != nil && bi.isOfInterest(in.Prevout.PkScript) {
				update.ClaimedInputs = append(update.ClaimedInputs, Outpoint{TxID: in.TxID, Vout: in.Vout})
			}
		}

		for vout, out := range tx.Outputs {
			if !bi.isOfInterest(out.PkScript) {
				continue
			}

			update.Created = append(update.Created, &UTXO{
				TxID: tx.TxID, Vout: uint32(vout),
				Value: out.Value, PkScript: out.PkScript, Address: out.Address,
				Height: header.Height, Coinbase: tx.Coinbase,
			})
		}
	}

	return update
}

func (bi *BlockIndexer) isOfInterest(pkScript []byte) bool {
	_, ok := bi.scripts[string(pkScript)]

	return ok
}

func fatal(format string, args ...any) error {
	return errors.Join(ErrBlockIndexerFatal, fmt.Errorf(format, args...))
}
