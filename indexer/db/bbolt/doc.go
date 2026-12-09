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
//	UTXOs             txid+vout (32+4 bytes)    -> indexer.UTXO  (spent ones stay, with their spend)
//	RevertedTxs       txid (32 bytes)           -> indexer.RevertedTx
//
// Hash keys hold the bytes of the usual hex form of the hash (the reverse of the internal byte
// order), so the keys of the UTXOs sort the way their hex strings do. Records hold no wall-clock
// time: two databases fed the same blocks hold the same records for them.
//
// A block is written in one bbolt transaction with its transactions, UTXO changes, outbox
// entries and the latest point, so a crash leaves the database at a block boundary. One process
// may open the file at a time.
package bbolt
