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
// indexer takes from it the heights, the proof of work and the retarget of the headers, and the
// prevouts (so the fees). The provider checks that a block hashes to its header, that the
// transactions give the Merkle root, that the witness data matches the BIP141 witness commitment
// and that fees match the prevouts; nothing here verifies proof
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
// interest. Tx.VSize comes from witness data that the provider checks against the block's witness
// commitment; the prevout values behind Tx.Fee are the node's word.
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
// # Tracked rune
//
// With BlockIndexerConfig.Rune the balances of one rune are followed over all transactions of the
// confirmed blocks, whoever they belong to, because runes move with every spend of an output that has
// them, with or without a runestone. The balances change in the database transaction of the block and
// are reverted with it, except for the block of the etching: when a reorg replaces that one the indexer
// stops (ErrEtchingReplaced). See RuneDatabase, GetRuneSupply, UTXO.Runes and Tx.Runes. The balances of other
// runes are not known; TxRunes.ForeignRunes only lists what the edicts claim.
//
// # Head view and the fee rate
//
// Next to the confirmed view the indexer keeps per-block fee statistics for the blocks above the
// confirmed height (the unconfirmed queue, the "head view"), keyed by height and block hash. The
// head view exists for the fee rate only: head blocks are never used for UTXOs, deposits, the
// outbox or batch confirmation, and nothing but BlockFeeStats is stored for them. A head block is
// fetched once when it joins the queue (getblock with verbosity 3) and once more when it is
// confirmed, but only within FeeStatsLookback blocks of the node's tip: catching up from far below
// fetches each block once. A head block whose statistics cannot be computed is alerted on AlertCh
// (ErrHeadFeeStatsUnavailable), has no row and does not stop the indexing. Confirmed statistics
// older than FeeStatsRetention blocks are pruned. The statistics of a confirmed block are stored
// with the block, in the same database
// transaction, and the head row of that block is dropped. RollBackward deletes the head statistics
// above the common ancestor, and they are computed again for the blocks of the new branch; a start
// of the indexer drops them all and the replay of the unconfirmed blocks recomputes them. A deep
// reorg that reverts confirmed blocks also removes their statistics. With a confirmation depth of
// 1 there is no head: the tip block is confirmed at once.
//
// ComputeBlockFeeStats gives the weight-weighted fee rate percentiles (10, 25, 50, 75, 90) exactly
// as Bitcoin Core's getblockstats defines them, in sat/kvB integers: floor(fee * 4000 / weight) per
// transaction (the coinbase is left out), so floor(percentile / 1000) is the sat/vB value
// getblockstats reports. A block without transactions besides the coinbase has all zeros. A block
// whose prevouts are missing gives no statistics (fail closed): the call is repeated and nothing is
// stored. A database written before fee statistics existed opens as it is (the new buckets are
// added); its old confirmed blocks have no statistics and GetFeeStats answers
// ErrFeeStatsUnavailable for them.
//
// FeeRateSource is what the batcher calls. H_fee = roundDown(tip, HeightRoundingThreshold) -
// TipOffset, where tip is the newest block with statistics (GetFeeTip); the base rate is the
// 75th percentile of the block at H_fee clamped to [MinFeeRate, MaxFeeRate], all integers in
// sat/kvB, so validators that see the same block at H_fee compute the same rate whatever height
// they started at or whether they restarted. The base rate is the median P75 of Window blocks
// (default 1) ending at H_fee; Reference reads the tip and the window in one database snapshot and,
// with a chain source, fails when the fee tip lags the node by more than MaxTipLag or a window
// block is not the node's block at its height. MaxFeeRate has no default. FeeRateSource.Reference also
// returns the hash of the
// block at H_fee: the batcher must check that it is on its own best chain. IsNearRoundingBoundary
// is the no-batch-period rule (the pattern of getNumberWithRoundingThresholdRoundDown): near a
// boundary Reference fails with ErrNonActiveFeePeriod. A missing block, missing statistics or an
// H_fee below the first indexed block is a typed error (ErrFeeStatsUnavailable,
// ErrHeightNotIndexed), never a default rate. Validators that see different blocks at H_fee
// (a reorg of that height) sign different transactions, and the missing quorum only costs time.
//
// # Extension points
//
// ConfirmedBlockHandler is called after each confirmed block with the block and its relevant
// transactions.
package indexer
