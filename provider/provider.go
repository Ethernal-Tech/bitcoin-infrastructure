package provider

import (
	"context"
	"math"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// FeeRate is a fee rate in satoshis per virtual byte (sat/vB), the unit wallets and explorers
// show. bitcoind reports fee rates in BTC per kvB and Esplora in sat/vB; both backends convert,
// so a FeeRate means the same whichever backend produced it. A transaction of V vbytes pays
// V * FeeRate satoshis.
type FeeRate float64

// feeRateFromSatPerKvB converts a whole number of sat/kvB to a FeeRate.
func feeRateFromSatPerKvB(satPerKvB int64) FeeRate {
	return FeeRate(float64(satPerKvB) / vbytesPerKvB)
}

// SatPerKvB returns the fee rate in sat/kvB, the integer unit the indexer stores, rounded to
// the nearest whole number.
func (f FeeRate) SatPerKvB() int64 {
	v := float64(f) * vbytesPerKvB

	switch {
	case math.IsNaN(v) || v <= 0:
		return 0
	case v >= math.MaxInt64:
		return math.MaxInt64
	default:
		return int64(math.Round(v))
	}
}

// Utxo is an unspent transaction output of an address.
type Utxo struct {
	OutPoint wire.OutPoint
	// Value is the amount in satoshis.
	Value int64
	// Confirmed is false for an output of a transaction that is still in the mempool.
	Confirmed bool
	// BlockHeight is the height of the block that holds the output; 0 when it is unconfirmed.
	BlockHeight int64
}

// Tip is the best block of the chain.
type Tip struct {
	Height int64
	Hash   chainhash.Hash
}

// TxState tells where a transaction is.
type TxState int

const (
	// TxStateNotFound means the backend knows no such transaction.
	TxStateNotFound TxState = iota
	// TxStateMempool means the transaction waits in the mempool.
	TxStateMempool
	// TxStateConfirmed means the transaction is in a block of the best chain.
	TxStateConfirmed
)

func (s TxState) String() string {
	switch s {
	case TxStateNotFound:
		return "not found"
	case TxStateMempool:
		return "mempool"
	case TxStateConfirmed:
		return "confirmed"
	default:
		return "unknown"
	}
}

// TxStatus is the state of a transaction and, once it is confirmed, the block that holds it.
type TxStatus struct {
	State TxState
	// BlockHeight is the height of the block that holds the transaction (TxStateConfirmed only).
	BlockHeight int64
	// BlockHash is the hash of the block that holds the transaction (TxStateConfirmed only).
	BlockHash chainhash.Hash
	// BlockTime is the block timestamp in Unix seconds (TxStateConfirmed only; 0 if unknown).
	BlockTime int64
}

// ITxProvider is the chain data every component uses to talk to Bitcoin: the bridge components
// reach it over bitcoind JSON-RPC (BitcoindClient), the website, which runs no node, over an
// Esplora-style REST API (EsploraClient).
//
// Every method honours ctx cancellation and deadlines. Failures that a backend recognises are
// reported as the sentinel errors of this package (ErrNotFound, ErrAlreadyKnown, ...), so
// callers test them with errors.Is whatever the backend.
type ITxProvider interface {
	// GetUtxos lists the unspent outputs of addr. The backends differ in whether unconfirmed
	// outputs are included; see their documentation.
	GetUtxos(ctx context.Context, addr string) ([]Utxo, error)
	// GetTip returns the best block.
	GetTip(ctx context.Context) (Tip, error)
	// EstimateFeeRate returns the fee rate in sat/vB that gets a transaction confirmed within
	// about confTarget blocks. It returns ErrNoFeeEstimate when the backend has no estimate.
	EstimateFeeRate(ctx context.Context, confTarget int) (FeeRate, error)
	// Broadcast submits tx to the network and returns its txid. A transaction the network
	// already has is reported as ErrAlreadyKnown or ErrAlreadyInChain, one that spends outputs
	// that do not exist or are spent as ErrMissingInputs; callers that only need the
	// transaction to be on its way treat the first two as success, and for them the txid
	// computed from tx is returned along with the error. (bitcoind itself returns
	// the txid for a transaction already in its mempool; an Esplora server relays whatever its
	// node says.)
	Broadcast(ctx context.Context, tx *wire.MsgTx) (chainhash.Hash, error)
	// GetTx returns the transaction with the given txid, or ErrNotFound.
	GetTx(ctx context.Context, txid chainhash.Hash) (*wire.MsgTx, error)
	// GetTxStatus tells whether the transaction is unknown, in the mempool or confirmed.
	GetTxStatus(ctx context.Context, txid chainhash.Hash) (TxStatus, error)
}

const (
	vbytesPerKvB   = 1000
	satsPerBTC     = 100_000_000
	maxAmountChars = 40
	// maxSatoshi is the Bitcoin supply cap, 21,000,000 BTC, in satoshis: no amount a node
	// reports can be larger.
	maxSatoshi = 21_000_000 * satsPerBTC

	// DefaultMaxFeeRate is the fee rate in sat/vB above which a backend's answer is refused as
	// invalid (see BitcoindConfig.MaxFeeRate).
	DefaultMaxFeeRate FeeRate = 10_000
)
