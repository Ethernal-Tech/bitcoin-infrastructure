package indexer

import (
	"errors"
	"fmt"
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
	db      Database
	handler ConfirmedBlockHandler
	logger  hclog.Logger

	mutex sync.Mutex
	// latest is the last confirmed block, or the point before the first block to index when
	// nothing is stored; nil before Reset.
	latest *BlockPoint
	// queue holds the unconfirmed headers, oldest first; each extends the one before.
	queue []BlockHeader
}

var (
	_ BlockSyncerHandler = (*BlockIndexer)(nil)
	_ AnchorHeighter     = (*BlockIndexer)(nil)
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

	if err := db.CheckMeta(newMeta(config, scripts)); err != nil {
		return nil, err
	}

	return &BlockIndexer{
		config:  config,
		params:  params,
		depth:   int(config.ConfirmationBlockCount),
		scripts: scripts,
		db:      db,
		handler: handler,
		logger:  logger,
	}, nil
}

func newMeta(config BlockIndexerConfig, scripts map[string]struct{}) Meta {
	encoded := make([]string, 0, len(scripts))

	for script := range scripts {
		encoded = append(encoded, fmt.Sprintf("%x", script))
	}

	slices.Sort(encoded)

	return Meta{
		SchemaVersion: SchemaVersion, Network: config.Network.String(), Scripts: encoded, StartHeight: config.StartHeight,
		ConfirmationBlockCount: config.ConfirmationBlockCount, StartHash: config.StartHash,
	}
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
	if err := bi.db.DeleteHeadFeeStatsAbove(point.Height); err != nil {
		return BlockPoint{}, fmt.Errorf("drop head fee statistics: %w", err)
	}

	bi.latest = &point
	bi.queue = nil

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

		return nil
	}

	// A pinned start hash names the block at StartHeight. A chain that continues from below it
	// replaces that block, so the pin is broken: stop before anything is reverted or re-anchored.
	if bi.config.StartHash != "" && point.Height < bi.config.StartHeight {
		return fatal("chain continues from %s, below the start height %d whose block is pinned by the start hash %s",
			point, bi.config.StartHeight, bi.config.StartHash)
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

		return nil
	}

	if point.Height > bi.latest.Height {
		return fatal("roll backward to %s, a block that is neither confirmed nor queued", point)
	}

	// The new chain replaces a confirmed block.
	if bi.config.DeepReorgPolicy != DeepReorgRevert {
		return errors.Join(ErrBlockIndexerFatal, fmt.Errorf("%w: chain continues from %s, below the latest confirmed %s",
			ErrDeepReorg, point, bi.latest))
	}

	bi.logger.Warn("Deep reorg: reverting confirmed blocks", "to", point.String(), "latest", bi.latest.String())

	if err := bi.db.RevertTo(point); err != nil {
		return errors.Join(ErrBlockIndexerFatal, fmt.Errorf("revert to %s: %w", point, err))
	}

	bi.latest = &point
	bi.queue = nil

	return nil
}

// dropHeadStatsAbove deletes the head fee statistics of the blocks the new chain replaced: the
// ones above point. They are recomputed when the new branch is rolled forward.
func (bi *BlockIndexer) dropHeadStatsAbove(point BlockPoint) error {
	if err := bi.db.DeleteHeadFeeStatsAbove(point.Height); err != nil {
		return fmt.Errorf("drop head fee statistics above %s: %w", point, err)
	}

	return nil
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

	// The queue holds depth-1 blocks. With one more the oldest has depth confirmations.
	if len(bi.queue) < bi.depth-1 {
		// A head block: only its fee statistics are kept, nothing else of it is used.
		head, err := bi.headFeeStats(header, retriever)
		if err != nil {
			return nil, nil, err
		}

		if err := bi.db.SaveHeadFeeStats(head); err != nil {
			return nil, nil, fmt.Errorf("store head fee statistics of %s: %w", header.Point(), err)
		}

		bi.queue = append(bi.queue, header)

		return nil, nil, nil
	}

	toConfirm := header

	var head *BlockFeeStats

	if bi.depth > 1 {
		toConfirm = bi.queue[0]

		var err error
		if head, err = bi.headFeeStats(header, retriever); err != nil {
			return nil, nil, err
		}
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

// headFeeStats computes the fee statistics of a head block. It fails closed: a block whose
// prevouts are missing gives no statistics and the call is repeated.
func (bi *BlockIndexer) headFeeStats(header BlockHeader, retriever BlockRetriever) (*BlockFeeStats, error) {
	block, err := fetchBlock(header, retriever)
	if err != nil {
		return nil, err
	}

	return ComputeBlockFeeStats(block)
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

	feeStats, err := ComputeBlockFeeStats(block)
	if err != nil {
		return nil, nil, err
	}

	update := bi.buildUpdate(header, allTxs)
	update.FeeStats = feeStats
	update.HeadFeeStats = head

	relevant, err := bi.db.ApplyConfirmedBlock(update)
	if err != nil {
		if errors.Is(err, ErrNotContiguous) || errors.Is(err, ErrStartHeightTooHigh) {
			return nil, nil, errors.Join(ErrBlockIndexerFatal, err)
		}

		return nil, nil, fmt.Errorf("store block %s: %w", header.Point(), err)
	}

	return update.Block, relevant, nil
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
		Txs: allTxs,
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
