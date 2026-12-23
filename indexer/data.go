package indexer

import (
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/chainhash/v2"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/runes"
)

var (
	// ErrBlockIndexerFatal wraps every error after which the indexer must not continue and an
	// operator has to step in: a reorg deeper than the confirmation depth (with the default
	// policy) or an inconsistency between the node and the stored state. Retrying cannot help.
	ErrBlockIndexerFatal = errors.New("block indexer fatal error")
	// ErrDeepReorg is the cause of a fatal error when the node's chain replaces a block the
	// indexer already confirmed and the policy is DeepReorgFatal.
	ErrDeepReorg = errors.New("reorg deeper than the confirmation depth")
	// ErrNotFound is returned by the read API when the requested block, transaction or height is
	// not in the store.
	ErrNotFound = errors.New("not found")
	// ErrHeightNotConfirmed is returned by the UTXO queries for a height above the latest
	// confirmed block.
	ErrHeightNotConfirmed = errors.New("height is not confirmed yet")
	// ErrHeightNotIndexed is returned by the UTXO queries for a height below the first block the
	// indexer processed; the coins at the addresses of interest before it are not known.
	ErrHeightNotIndexed = errors.New("height is below the first indexed block")
	// ErrNotContiguous is returned when a block does not extend the last block the indexer holds.
	ErrNotContiguous = errors.New("block does not extend the indexed chain")
	// ErrStoreMismatch is returned when the database was created for another network or another
	// set of addresses of interest than the one configured: its UTXO set would be incomplete.
	ErrStoreMismatch = errors.New("database was created with a different configuration")
	// ErrStartHeightTooHigh is the cause of a fatal error when an input spends an output the node
	// says is at an address of interest, but the indexer never saw that output created: the coin
	// predates StartHeight, or the node lies about the script of a prevout. The UTXO set would be
	// incomplete. The error repeats on every restart. Remedies: lower StartHeight and reindex into a
	// new database file, or replace or check the node. A false prevout script halts the indexer, no
	// worse than a faked deep reorg. The check catches spends only, not receipts.
	ErrStartHeightTooHigh = errors.New("a coin of interest predates the start height")
	// ErrSchemaMismatch is returned when the database was written with another storage layout
	// (Meta.SchemaVersion). Its data cannot be read by this version: reindex into a new file. A
	// reindex offers every past transaction again as unprocessed, so the consumer must deduplicate
	// by txid:vout before acting.
	ErrSchemaMismatch = errors.New("database has another storage schema: delete it and reindex")
	// ErrInvalidConfig is returned for a configuration the indexer refuses to start with.
	ErrInvalidConfig = errors.New("invalid indexer config")
)

// UnknownTxsError is returned by MarkConfirmedTxsProcessed for transactions that are neither
// stored nor reverted. The rest of the batch has been marked.
type UnknownTxsError struct {
	TxIDs []Hash
}

func (e *UnknownTxsError) Error() string {
	return fmt.Sprintf("%d transactions not marked processed: unknown to the store", len(e.TxIDs))
}

// Unwrap makes errors.Is(err, ErrNotFound) true.
func (e *UnknownTxsError) Unwrap() error { return ErrNotFound }

// Hash is a block hash or a txid, serialized in JSON as the usual byte-reversed hex string.
type Hash = chainhash.Hash

// HexBytes is a byte string that serializes as hex in JSON, so the stored records can be read
// by people and other tools.
type HexBytes []byte

// MarshalText implements encoding.TextMarshaler.
func (h HexBytes) MarshalText() ([]byte, error) {
	return []byte(hex.EncodeToString(h)), nil
}

// UnmarshalText implements encoding.TextUnmarshaler.
func (h *HexBytes) UnmarshalText(text []byte) error {
	raw, err := hex.DecodeString(string(text))
	if err != nil {
		return fmt.Errorf("hex bytes: %w", err)
	}

	*h = raw

	return nil
}

// SchemaVersion is the version of the storage layout; it is bumped by every change of it.
const SchemaVersion = 2

// BeforeGenesisHeight is the height of the point before the genesis block.
const BeforeGenesisHeight = -1

// BlockPoint identifies a block on the chain.
type BlockPoint struct {
	Height int64 `json:"height"`
	Hash   Hash  `json:"hash"`
}

// HashKnown is false for the point Reset returns when the indexer starts from the configured
// height: only the height before the first block to index is known then, and the syncer fills
// the hash in from the node.
func (p BlockPoint) HashKnown() bool {
	return p.Hash != Hash{}
}

func (p BlockPoint) String() string {
	return fmt.Sprintf("(%d, %s)", p.Height, p.Hash)
}

// BlockHeader is what the syncer hands to RollForward: the position of a block on the chain.
type BlockHeader struct {
	Height   int64 `json:"height"`
	Hash     Hash  `json:"hash"`
	PrevHash Hash  `json:"prevHash"`
	// Time is the block timestamp in Unix seconds.
	Time int64 `json:"time"`
}

// Point returns the block point of the header.
func (h BlockHeader) Point() BlockPoint {
	return BlockPoint{Height: h.Height, Hash: h.Hash}
}

// Block is a confirmed block as stored. Only the transactions that touch an address of interest
// are listed in TxIDs; TxCount is the number of all transactions of the block.
type Block struct {
	Height   int64  `json:"height"`
	Hash     Hash   `json:"hash"`
	PrevHash Hash   `json:"prevHash"`
	Time     int64  `json:"time"`
	TxCount  uint32 `json:"txCount"`
	TxIDs    []Hash `json:"txids"`
}

// Point returns the block point of the block.
func (b *Block) Point() BlockPoint {
	return BlockPoint{Height: b.Height, Hash: b.Hash}
}

// TxOutput is an output of a transaction.
type TxOutput struct {
	// Value is in satoshis.
	Value    int64    `json:"value"`
	PkScript HexBytes `json:"script"`
	// Address is the address of the script, empty for scripts that have none (OP_RETURN,
	// non-standard scripts, bare multisig, P2PK).
	Address string `json:"address,omitempty"`
}

// TxInput is an input of a transaction with the output it spends.
type TxInput struct {
	// TxID and Vout are the outpoint spent; for a coinbase input they are the null outpoint.
	TxID     Hash   `json:"txid"`
	Vout     uint32 `json:"vout"`
	Sequence uint32 `json:"sequence"`
	// Prevout is the spent output as the node reported it (getblock verbosity 3); nil only for
	// the input of a coinbase transaction.
	Prevout *TxOutput `json:"prevout,omitempty"`
}

// OpReturn is the payload of an OP_RETURN output: the data pushes that follow the opcode,
// concatenated in order. Data is empty when the script holds no push or is malformed.
type OpReturn struct {
	Vout uint32   `json:"vout"`
	Data HexBytes `json:"data"`
}

// Tx is a confirmed transaction.
type Tx struct {
	TxID      Hash  `json:"txid"`
	Height    int64 `json:"height"`
	BlockHash Hash  `json:"blockHash"`
	// Index is the position of the transaction in its block, 0 for the coinbase.
	Index    uint32 `json:"index"`
	Coinbase bool   `json:"coinbase,omitempty"`

	Inputs    []TxInput  `json:"inputs"`
	Outputs   []TxOutput `json:"outputs"`
	OpReturns []OpReturn `json:"opReturns,omitempty"`
	// Fee is in satoshis, 0 for a coinbase.
	Fee int64 `json:"fee"`
	// VSize is the virtual size in vbytes (weight / 4, rounded up). It depends on the witness data,
	// which the provider checks against the block's BIP141 witness commitment; the prevout values
	// behind Fee are the node's word.
	VSize int64 `json:"vsize"`
	// Runes is what the transaction does with the tracked rune (BlockIndexerConfig.Rune), nil when it
	// has nothing to do with it.
	Runes *TxRunes `json:"runes,omitempty"`
}

// Outpoint identifies an output of a transaction.
type Outpoint struct {
	TxID Hash   `json:"txid"`
	Vout uint32 `json:"vout"`
}

func (o Outpoint) String() string {
	return fmt.Sprintf("%s:%d", o.TxID, o.Vout)
}

// UTXO is an output at an address of interest.
type UTXO struct {
	TxID  Hash   `json:"txid"`
	Vout  uint32 `json:"vout"`
	Value int64  `json:"value"`

	PkScript HexBytes `json:"script"`
	Address  string   `json:"address,omitempty"`
	// Height is the height of the block that created the output.
	Height   int64 `json:"height"`
	Coinbase bool  `json:"coinbase,omitempty"`
	// SpentHeight and SpentBy are set once a confirmed block spends the output; they are kept so
	// the set can be queried as of an earlier height. The query results leave them empty: an
	// output returned for height H was unspent at H.
	SpentHeight int64 `json:"spentHeight,omitempty"`
	SpentBy     *Hash `json:"spentBy,omitempty"`
	// Runes is the amount of the tracked rune (BlockIndexerConfig.Rune) that the output carries. A
	// transaction that spends such an output has to say where the runes go.
	Runes runes.Uint128 `json:"runes,omitzero"`
}

// Outpoint returns the outpoint of the UTXO.
func (u *UTXO) Outpoint() Outpoint {
	return Outpoint{TxID: u.TxID, Vout: u.Vout}
}

// RevertedTx records a transaction that a deep reorg removed from the confirmed view. The record
// is deleted when the transaction confirms again.
type RevertedTx struct {
	TxID      Hash  `json:"txid"`
	Height    int64 `json:"height"`
	BlockHash Hash  `json:"blockHash"`
	// Processed is true when the transaction had already been handed out and marked processed;
	// the consumer may have acted on it.
	Processed bool `json:"processed"`
}

// Meta is what a database remembers about the configuration it was filled under.
type Meta struct {
	// SchemaVersion is the storage layout version (SchemaVersion constant).
	SchemaVersion int    `json:"schemaVersion"`
	Network       string `json:"network"`
	// Scripts are the scriptPubKeys of the addresses of interest, sorted and hex encoded.
	Scripts []string `json:"scripts"`
	// StartHeight, ConfirmationBlockCount and StartHash are pinned too: another value would change
	// what the stored view means.
	StartHeight            int64  `json:"startHeight"`
	ConfirmationBlockCount uint   `json:"confirmationBlockCount"`
	StartHash              string `json:"startHash,omitempty"`
	// Rune is the id of the tracked rune and RuneScripts are the bridging scripts it is expected at,
	// sorted and hex encoded. Both are empty when no rune is tracked.
	Rune        string   `json:"rune,omitempty"`
	RuneScripts []string `json:"runeScripts,omitempty"`
}

// ConfirmedBlockUpdate is everything one confirmed block changes, applied in a single atomic
// database transaction.
type ConfirmedBlockUpdate struct {
	// Block is the block to store; the database fills in Block.TxIDs.
	Block *Block
	// Txs are all transactions of the block, in block order. The database decides which of them
	// are relevant: those that create one of Created, and those that spend an output of its own
	// UTXO set. What the node reported about the spent outputs is not used for that decision.
	Txs []*Tx
	// Created are the outputs of the block at addresses of interest.
	Created []*UTXO
	// ClaimedInputs are the outpoints of inputs whose prevout, as the node reported it, has a
	// script of interest. They never decide what is credited or spent (the own UTXO set does);
	// the database fails the block with ErrStartHeightTooHigh for one that is neither in its
	// UTXO set nor created in the block.
	ClaimedInputs []Outpoint
	// Rune is the rune whose balances the database follows, nil for none. The database sets Runes of
	// the transactions and of the created outputs.
	Rune *RuneRules
	// FeeStats are the fee statistics of the block, stored with it; the BlockIndexer always sets
	// them. When nil none are stored.
	FeeStats *BlockFeeStats
	// HeadFeeStats, when set, are stored in the same database transaction as the head statistics of
	// the newest block above Block. The head statistics of Block and of the blocks below it are
	// removed: they are confirmed now.
	HeadFeeStats *BlockFeeStats
	// FeeStatsRetention is the number of blocks, Block and those below it, whose confirmed fee
	// statistics are kept; older ones are deleted in the same transaction. Zero means DefaultFeeStatsRetention.
	FeeStatsRetention uint64
}
