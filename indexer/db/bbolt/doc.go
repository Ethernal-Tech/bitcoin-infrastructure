// Package bbolt implements the indexer storage (indexer.Database, which includes the read API
// indexer.StorageHandler) on top of a bbolt database.
//
// The layout follows the cardano-infrastructure indexer: one bucket per kind of record, the value
// is the JSON of the record and the key is a fixed-width big-endian encoding, so a cursor walks
// the records in order. The layout is public API, as apex-bridge reads the file directly.
//
//	Meta              "config"                  -> indexer.Meta (network and addresses of interest)
//	LatestBlockPoint  "default"                 -> indexer.BlockPoint of the latest confirmed block
//	ConfirmedBlocks   height (8 bytes)          -> indexer.Block
//	BlockHeights      block hash (32 bytes)     -> height (8 bytes)
//	TXs               txid (32 bytes)           -> indexer.Tx
//	UnprocessedTxs    height+index (8+4 bytes)  -> txid          (outbox, oldest first)
//	ProcessedTxs      height+index (8+4 bytes)  -> txid
//	UTXOs             txid+vout (32+4 bytes)    -> indexer.UTXO  (the live set: unspent outputs only)
//	SpentUTXOs        spentHeight+txid+vout     -> indexer.UTXO  (spend history, with SpentHeight and SpentBy)
//	CreatedUTXOs      height+txid+vout          -> 1 (index of the outputs a block created, for reverts)
//	RevertedTxs       txid (32 bytes)           -> indexer.RevertedTx (deleted when the tx confirms again)
//	ConfirmedFeeStats height (8 bytes)          -> indexer.BlockFeeStats (fee rate percentiles of a confirmed block)
//	HeadFeeStats      height+hash (8+32 bytes)  -> indexer.BlockFeeStats (blocks above the confirmed one; fees only)
//
//	RuneOutpoints        txid+vout (32+4 bytes) -> indexer.RuneOutpoint (unspent, any address)
//	SpentRuneOutpoints   spentHeight+txid+vout  -> indexer.RuneOutpoint (for reverts)
//	CreatedRuneOutpoints height+txid+vout       -> 1 (for reverts)
//	RuneStates           height (8 bytes)       -> indexer.RuneState (only for blocks that change it)
//
// The rune buckets are empty unless a rune is tracked. The two fee statistics buckets are added to a
// database that lacks them when it is opened; the blocks stored before have no statistics.
//
// Hash keys hold the bytes of the usual hex form of the hash (the reverse of the internal byte
// order), so the keys of the UTXOs sort the way their hex strings do. Records hold no wall-clock
// time. The UTXO set as of height H is the live set plus the spent rows with a spent height above
// H (all created at or below H are kept), so a query reads the live set and only the spent rows
// above H, and a revert walks only the rows above the revert height.
//
// A block is written in one bbolt transaction with its transactions, UTXO changes, outbox
// entries and the latest point, so a crash leaves the database at a block boundary. One process
// may open the file at a time: bbolt takes an exclusive lock, so the readers of the store (apex-bridge)
// use the same in-process *BBoltDatabase as the indexer.
package bbolt
