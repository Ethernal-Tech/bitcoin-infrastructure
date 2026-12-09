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
// A reorg that replaces the block before the start height (the anchor) while nothing is confirmed
// makes the indexer re-anchor on the new chain; once blocks are confirmed it is a deep reorg.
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
// undo data) the pass fails, nothing is stored and it is retried on the next poll. After
// PrevoutFailureThreshold failed passes at the same position ErrPersistentPrevoutsUnavailable is sent once on
// AlertCh (a non-fatal alert; the syncer keeps retrying).
//
// # What is trusted
//
// Each validator must run its own fully validating node (or a provider it trusts as much): the
// indexer takes from it the heights, the proof of work and the retarget of the headers, the
// witness data and the prevouts. The provider checks that a block hashes to its header, that the
// transactions give the Merkle root and that fees match the prevouts; nothing here verifies proof
// of work. BlockIndexerConfig.StartHash only pins the block at the start height, so a node on the
// wrong chain is caught at the start; with StartHash set, a reorg of the anchor (the block below
// the start height) or of the start block itself is fatal, never reverted: at once when the
// indexer knows the anchor's hash, otherwise when the node serves the new start block.
// Proof of work and retarget verification is a follow-up.
//
// ErrStartHeightTooHigh stops the indexer when an input spends a coin the node says is at an
// address of interest but the indexer never saw created: either StartHeight is above that coin,
// or the node lies about a prevout script. It repeats on every restart. Remedies: lower
// StartHeight and reindex into a new database file, or replace or check the node. A false prevout
// script halts the indexer, no worse than a faked deep reorg. The check catches spends only, not
// receipts, so all validators must share StartHeight and StartHash (bridge-wide configuration).
// A reindex (also after ErrSchemaMismatch) offers every past transaction again as unprocessed: the
// consumer must deduplicate by txid:vout before acting.
//
// Which transactions spend an output of the UTXO set is decided from the indexer's own set
// (the outpoints in the transaction), never from the prevout scripts the node reports.
//
// # Determinism
//
// The consensus-relevant part of the stored view depends only on the chain and the
// configuration: blocks (hash, parent, time, transaction ids), transactions (txids, outpoints,
// outputs, resolved prevouts, fee), the UTXO set and the outbox order. The records are built in
// block and index order, keyed by fixed-width big-endian encodings and hold no wall-clock time.
// Two indexers that cover the same blocks agree on all of that, whatever heights they started at,
// provided the first block they index is at or below the first block that pays an address of
// interest. Fields that depend on witness data (Tx.VSize) are the node's word, as the Merkle root
// does not commit to witnesses, and are not part of that guarantee.
//
// # Read API
//
// apex-bridge reads the store directly through StorageHandler: the latest confirmed point, a
// confirmed block by height or hash, the height-hash lookup, the UTXOs at the addresses of
// interest as of a confirmed height (sorted by txid in display-hex order, then vout), and a
// transaction by txid. bbolt takes an exclusive lock on its file, so the readers must run in the
// indexer's process and share its database object (*bbolt.BBoltDatabase); a second process cannot
// open the file. The outbox is Database.GetUnprocessedConfirmedTxs and
// MarkConfirmedTxsProcessed. See the bucket layout in indexer/db/bbolt.
//
// # Extension points
//
// ConfirmedBlockHandler is called after each confirmed block with the block and its relevant
// transactions. A head view that follows the tip (for fee statistics) is another
// BlockSyncerHandler over the same ChainSource with a store of its own and a confirmation depth of
// one; it shares nothing with the confirmed view and must never feed UTXOs or deposits.
package indexer
