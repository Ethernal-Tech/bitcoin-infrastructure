// Package indexer follows a Bitcoin chain over bitcoind JSON-RPC and keeps the state the bridge
// needs: confirmed blocks with a reorg-safe confirmation queue, the UTXO set of the addresses of
// interest, and an outbox of confirmed transactions. Every validator runs it against its own
// node endpoint and must reach the same view, because signatures only match when the data does.
//
// # Parts
//
// BlockSyncer polls getbestblockhash (a HeadTrigger such as ZMQHashBlockTrigger only cuts the
// wait short, polling stays the source of truth), finds where the node's chain leaves the one the
// handler holds and feeds the handler: RollBackward to the common ancestor, then RollForward for
// every block above it. BlockIndexer is the BlockSyncerHandler. It keeps the newest
// ConfirmationBlockCount-1 blocks in memory as unconfirmed and stores a block when it is
// ConfirmationBlockCount deep (the tip block has 1 confirmation; the default is 6): the block
// with its transactions that touch an address of interest, the UTXO changes and the outbox
// entries go into one atomic database transaction. indexer/db/bbolt implements Database.
//
// # Reorgs
//
// A reorg that replaces fewer than ConfirmationBlockCount blocks only trims the unconfirmed
// queue; nothing stored changes, and a transaction in an orphaned block never reaches the outbox.
// A reorg that replaces a confirmed block is a deep reorg. With DeepReorgFatal (the default) the
// indexer stops with an error wrapping ErrBlockIndexerFatal and ErrDeepReorg, delivered on the
// syncer's ErrorCh, and stores nothing. With DeepReorgRevert it removes the replaced blocks, their
// transactions, UTXO changes and outbox entries from the store in one transaction, records the
// removed transactions (GetRevertedTxs) and continues on the new chain. A reverted transaction
// that had been marked processed and confirms again lands in the processed queue straight away,
// so a consumer is never offered it twice. Consumers should still key deposits by txid:vout.
//
// # Fail closed
//
// A block is stored only with the prevout of every input (getblock verbosity 3, checked by the
// provider against the transaction fee). When the node cannot give them (a pruned block without
// undo data) the pass fails, nothing is stored and it is retried on the next poll.
//
// # Determinism
//
// The stored confirmed view depends only on the chain and the configuration: the records are
// built from the blocks, iterated in block and index order, keyed by fixed-width big-endian
// encodings and hold no wall-clock time. Two indexers that cover the same blocks hold
// byte-identical records for them, whatever heights they started at, provided the first block
// they index is at or below the first block that pays an address of interest.
//
// # Read API
//
// apex-bridge reads the store directly through StorageHandler (bbolt: the same file or a
// read-only open of it): the latest confirmed point, a confirmed block by height or hash, the
// height-hash lookup, the UTXOs at the addresses of interest as of a confirmed height, and a
// transaction by txid. The outbox is Database.GetUnprocessedConfirmedTxs and
// MarkConfirmedTxsProcessed. See the bucket layout in indexer/db/bbolt.
//
// # Extension points
//
// ConfirmedBlockHandler is called after each confirmed block with the block and its relevant
// transactions. A head view that follows the tip (for fee statistics) is another
// BlockSyncerHandler over the same ChainSource with a store of its own and a confirmation depth of
// one; it shares nothing with the confirmed view and must never feed UTXOs or deposits.
package indexer
