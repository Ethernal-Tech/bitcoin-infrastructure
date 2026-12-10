package indexer

import (
	"context"

	"github.com/btcsuite/btcd/chainhash/v2"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
)

// ErrorEmitter is implemented by components that run in the background and report a failure
// they cannot recover from.
type ErrorEmitter interface {
	ErrorCh() <-chan error
}

// Closable is implemented by components that hold resources.
type Closable interface {
	Close() error
}

// ChainSource is the node the syncer follows; *provider.BitcoindClient implements it.
type ChainSource interface {
	GetBestBlockHash(ctx context.Context) (chainhash.Hash, error)
	GetBlockHash(ctx context.Context, height int64) (chainhash.Hash, error)
	GetBlockHeader(ctx context.Context, hash chainhash.Hash) (provider.BlockHeader, error)
	// GetBlockAtHeight fetches a block whose height the caller knows from its own header chain.
	GetBlockAtHeight(ctx context.Context, hash chainhash.Hash, height int64) (*provider.Block, error)
}

var _ ChainSource = (*provider.BitcoindClient)(nil)

// BlockRetriever gives the handler the full block (with prevouts) of a header it was handed.
// The handler asks only for the block it confirms, so the cost of getblock with verbosity 3 is
// paid once per confirmed block.
type BlockRetriever interface {
	GetBlock(header BlockHeader) (*provider.Block, error)
}

// BlockSyncerHandler consumes the chain the syncer follows. It is implemented by BlockIndexer.
//
// The syncer calls the methods one at a time. A method that returns an error that is not
// ErrBlockIndexerFatal must leave the handler unchanged, as the syncer repeats the call.
type BlockSyncerHandler interface {
	// RollForward delivers the next block of the chain, which extends the last block delivered.
	RollForward(header BlockHeader, retriever BlockRetriever) error
	// RollBackward tells that the chain continues from point, the last block both the previous
	// and the new chain contain; the blocks above it are gone.
	RollBackward(point BlockPoint) error
	// Reset is called when the syncer starts. It returns the point after which the syncer
	// delivers blocks: the last block already processed, or the one before the configured start
	// height (with an unknown hash) when nothing is stored.
	Reset() (BlockPoint, error)
}

// AnchorHeighter is optionally implemented by a BlockSyncerHandler that does not index the chain
// from its genesis block. AnchorHeight is the height of the block before the first block the
// handler indexes (BlockIndexer: StartHeight-1). The syncer never walks below it when it looks for
// the common ancestor after a reorg: when the anchor block itself is replaced, the new best-chain
// block at that height is the ancestor (the new anchor). Handlers without it are followed down to
// BeforeGenesisHeight.
type AnchorHeighter interface {
	AnchorHeight() int64
}

// HeadTrigger tells the syncer that the node may have a new best block, so it need not wait for
// the next poll. It is a hint only: the syncer still polls getbestblockhash and takes the chain
// from the node, so a missing or lying trigger costs latency, never correctness.
type HeadTrigger interface {
	Closable
	// Notifications receives a value when a new block may have arrived. Sends must not block the
	// trigger: a pending value is enough.
	Notifications() <-chan struct{}
}

// StorageHandler is the read API of the indexer store. apex-bridge reads the store through it
// directly (batcher, data fetcher, API, telemetry), so its semantics are part of the contract.
// bbolt takes an exclusive lock on its file, so the readers share the process, and the
// database object (*bbolt.BBoltDatabase), of the indexer.
//
// Every method sees a consistent snapshot. Heights are those of the Bitcoin chain. Only
// confirmed blocks are stored (fee statistics of head blocks apart, see FeeStatsStorage): a block
// is in the store once it has ConfirmationBlockCount confirmations, and a deep reorg (which only
// happens with DeepReorgRevert) removes blocks from it.
type StorageHandler interface {
	// GetLatestConfirmedPoint returns the highest confirmed block, or nil when none is stored.
	GetLatestConfirmedPoint() (*BlockPoint, error)
	// GetConfirmedBlockByHeight returns the confirmed block at height, or ErrNotFound.
	GetConfirmedBlockByHeight(height int64) (*Block, error)
	// GetConfirmedBlockByHash returns the confirmed block with the hash, or ErrNotFound.
	GetConfirmedBlockByHash(hash Hash) (*Block, error)
	// GetBlockHash returns the hash of the confirmed block at height, or ErrNotFound.
	GetBlockHash(height int64) (Hash, error)
	// GetBlockHeight returns the height of the confirmed block with the hash, or ErrNotFound.
	GetBlockHeight(hash Hash) (int64, error)
	// GetUTXOs returns the outputs at the addresses of interest that were unspent at the end of
	// the confirmed block at asOfHeight, sorted by (txid, vout), where txid is compared as the
	// 32 bytes of its usual hex form (what the string order of the hex gives). ErrHeightNotConfirmed
	// is returned for a height above the latest confirmed block, ErrHeightNotIndexed for one
	// below the first indexed block.
	GetUTXOs(asOfHeight int64) ([]*UTXO, error)
	// GetUTXOsByAddress is GetUTXOs limited to the outputs paying address.
	GetUTXOsByAddress(address string, asOfHeight int64) ([]*UTXO, error)
	// GetTx returns the confirmed transaction with the txid, or ErrNotFound. Only the
	// transactions that touch an address of interest are stored.
	GetTx(txid Hash) (*Tx, error)
	// GetRevertedTxs returns the transactions that deep reorgs removed and that are currently out
	// of the chain, ordered by txid. An entry is deleted when its transaction confirms again.
	GetRevertedTxs() ([]*RevertedTx, error)
}

// Database is the storage of the indexer: the read API plus the writes of the indexer and the
// outbox of the consumer.
type Database interface {
	StorageHandler
	Closable

	// CheckMeta stores meta on the first call and returns ErrStoreMismatch on a later call with
	// a different one.
	CheckMeta(meta Meta) error
	// ApplyConfirmedBlock stores a confirmed block with its relevant transactions and UTXO changes
	// in one atomic transaction and returns the relevant transactions (those that create an
	// output at an address of interest or spend an output of the database's own UTXO set). The
	// block must extend the latest stored one (ErrNotContiguous otherwise), and an input in
	// update.ClaimedInputs must be an output of the UTXO set or created in the block
	// (ErrStartHeightTooHigh otherwise); on any error nothing is stored.
	ApplyConfirmedBlock(update *ConfirmedBlockUpdate) ([]*Tx, error)
	// RevertTo removes every confirmed block above point with its transactions, UTXO changes and
	// fee statistics, removes all head statistics,
	// and records the removed transactions. Contract: point must be a stored block (its hash must
	// match; reverting to the latest block is an error, as there is nothing above it), or the
	// anchor of the store, the block below the first stored one. A revert to the anchor empties the
	// store, whatever the hash: with the hash of the first block's parent the new chain continues
	// from the same anchor, with another hash the anchor itself was replaced. It is not a no-op
	// either way, as every stored block is above the anchor. Any other point is ErrNotFound and
	// nothing changes. The caller decides whether replacing an anchor is acceptable (the
	// BlockIndexer refuses it under a pinned start hash before it calls RevertTo).
	RevertTo(point BlockPoint) error
	// GetUnprocessedConfirmedTxs returns up to maxCnt confirmed transactions the consumer has not
	// marked processed, oldest first (all of them when maxCnt is 0).
	GetUnprocessedConfirmedTxs(maxCnt int) ([]*Tx, error)
	// MarkConfirmedTxsProcessed moves transactions out of the unprocessed queue, found by txid.
	// It is idempotent: marking one that is already processed is a no-op. A transaction that a
	// deep reorg removed between the consumer's read and this call is remembered as processed, so
	// it lands in the processed queue if it confirms again. The known transactions of the batch
	// are always committed; one that is neither stored nor reverted is skipped, and the error
	// returned for that is an *UnknownTxsError (errors.As; it wraps ErrNotFound) that lists the
	// skipped txids. Retrying is safe but reports the same unknown txids again, so drop them from the
	// batch; what could be marked is marked.
	MarkConfirmedTxsProcessed(txs []*Tx) error
}

// ConfirmedBlockHandler is called after a block is confirmed and stored, with the transactions of
// the block that touch an address of interest. It is the extension point for per-block
// processing that needs no storage of its own. The outbox (GetUnprocessedConfirmedTxs) is the
// reliable way to consume transactions: an error returned here is only logged, as the block is
// already stored.
type ConfirmedBlockHandler func(block *Block, relevantTxs []*Tx) error

// FeeStatsStorage is the read API of the per-block fee statistics: of the confirmed blocks and of
// the head blocks above them. The batcher reads the fee rate through FeeRateSource over it. A
// database that implements it also implements FeeStatsDatabase for the BlockIndexer.
type FeeStatsStorage interface {
	// GetFeeStats returns the fee statistics of the block at height: of the confirmed block, or of
	// the head block above it. ErrHeightNotIndexed is returned for a height below the first indexed
	// block and ErrFeeStatsUnavailable when none are stored for the height, or when the stored
	// statistics are of another block than the confirmed one at that height.
	GetFeeStats(height int64) (*BlockFeeStats, error)
	// GetFeeTip returns the newest block the fee statistics cover: the highest head block, or the
	// latest confirmed block when there is no head block. It is nil when the store holds nothing.
	GetFeeTip() (*BlockPoint, error)
	// GetFeeSnapshot reads, in one database snapshot, the fee tip, the latest confirmed block and
	// the statistics of the window blocks that end at the block feeHeight(tip) returns (ascending
	// by height). feeHeight runs inside the read transaction: it must be pure and fast, and must not
	// call the store. An error of feeHeight is returned as it is. ErrFeeStatsUnavailable is returned
	// when the store has no tip or lacks a block of the window.
	GetFeeSnapshot(feeHeight func(tip BlockPoint) (int64, error), window uint) (*FeeSnapshot, error)
}

// FeeSnapshot is a consistent read of the fee statistics.
type FeeSnapshot struct {
	// Tip is the fee tip, Confirmed the latest confirmed block (nil when none is stored).
	Tip       BlockPoint
	Confirmed *BlockPoint
	// Stats are the statistics of the window, ascending by height.
	Stats []*BlockFeeStats
}

// FeeStatsDatabase is the write API of the fee statistics, implemented by the same database that
// implements Database. When the database given to NewBlockIndexer does not implement it, the
// indexer keeps no fee statistics.
type FeeStatsDatabase interface {
	FeeStatsStorage

	// SaveHeadFeeStats stores the fee statistics of a head block (a block above the latest
	// confirmed one), replacing any statistics stored for the same height.
	SaveHeadFeeStats(stats *BlockFeeStats) error
	// DeleteHeadFeeStatsAbove removes the head statistics above height (all of them for a height
	// at or below the latest confirmed block).
	DeleteHeadFeeStatsAbove(height int64) error
}

// TipHinter is optionally implemented by the BlockRetriever the syncer hands to the handler.
// NodeTipHeight is the height of the node's best block as of the current pass, or a negative value
// when it is not known. The indexer keeps fee statistics only for the blocks near it, so catching
// up from far below does not fetch every block twice.
type TipHinter interface {
	NodeTipHeight() int64
}

// IdleRetrier is optionally implemented by a BlockSyncerHandler that has work to repeat when the
// chain does not move: the syncer calls RetryMissing on every pass that finds the node's tip already
// delivered, so a failure at the newest block is not left until the next block arrives. It must
// respect its own backoff and must not fail the pass.
type IdleRetrier interface {
	RetryMissing(retriever BlockRetriever)
}

// AlertReceiver is optionally implemented by a BlockSyncerHandler that reports non-fatal problems
// (a head block whose fee statistics could not be computed). NewBlockSyncer gives it the function
// that puts an alert on the syncer's AlertCh. That channel holds one alert and drops the oldest
// unread one for a newer, so a head fee statistics alert may replace, or be replaced by, another
// alert (such as ErrPersistentPrevoutsUnavailable) when nobody reads fast enough.
type AlertReceiver interface {
	SetAlertFunc(alert func(error))
}
