package txbuilder

import (
	"cmp"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// Fee policy constants of the payout transactions. Every validator must use the same values, so
// the multipliers and the cancel delay are parameters with these defaults, not read from a node.
const (
	// DefaultBatchFeeMultiplierPct is the batch fee rate relative to the base rate, in percent
	// (1.20).
	DefaultBatchFeeMultiplierPct = 120
	// DefaultCancelFeeMultiplierPct is the cancel fee rate relative to the base rate, in percent
	// (1.75).
	DefaultCancelFeeMultiplierPct = 175
	// DefaultCancelAfterBlocks is how many blocks after the reference height cancel_b becomes
	// final.
	DefaultCancelAfterBlocks = 6
	// DefaultIncrementalRelayFee is the incremental relay fee, in sat/kvB, the cancel fee floor
	// assumes. It is Bitcoin Core's historical default; a node that runs a lower one accepts the
	// replacement too.
	DefaultIncrementalRelayFee = 1000
	// DefaultMinRelayFee is the minimum relay fee rate, in sat/kvB. No transaction of the
	// builders pays less than this rate, whatever the base rate: a node would not relay it.
	DefaultMinRelayFee = 1000
	// MaxBaseFeeRate is the highest base fee rate accepted, in sat/kvB (10,000 sat/vB, the
	// ceiling of the fee estimates of the provider package). It also keeps every fee product
	// far from overflowing int64.
	MaxBaseFeeRate = 10_000_000

	// maxMultiplierPct bounds the configurable multipliers (10x).
	maxMultiplierPct = 1000

	// vbytesPerKvB and pctDivisor turn "vsize x sat/kvB x percent" into satoshis.
	vbytesPerKvB = 1000
	pctDivisor   = 100
)

var (
	// ErrInvalidParams means the parameters of a builder are missing, out of range or
	// inconsistent.
	ErrInvalidParams = errors.New("invalid parameters")
	// ErrFeePoolInsufficient means the fee inputs and the fee receivers cannot pay the network
	// fee of the batch (or of its cancel), the anchor and a fee change output above dust.
	ErrFeePoolInsufficient = errors.New("fee pool insufficient")
	// ErrTooManyInputs means the transaction would need more inputs than the TRUC size limit
	// (or the signature limit of a witness) allows.
	ErrTooManyInputs = errors.New("too many inputs for one transaction")
	// ErrTooManyOutputs means the receivers alone do not fit the TRUC size limit of a batch
	// (10,000 vB) together with its fixed outputs and at least one bridging and one fee input.
	// The batcher splits the receivers over several batches; see ReceiverOutputBudget.
	ErrTooManyOutputs = errors.New("too many receiver outputs for one transaction")
	// ErrBridgingChangeDust means the bridging side cannot pay the receivers without leaving a
	// remainder below dust: the bridging address must lose exactly what the receivers and the
	// fee receivers add up to, so such a remainder can neither be an output nor go to the fee.
	// It is not transient: the same request set fails again. The batcher must change the set
	// (defer or split requests) or wait for new bridging UTXOs; it must not retry as is.
	ErrBridgingChangeDust = errors.New("bridging remainder below dust")
	// ErrFeeTooHigh means a boost would pay more than the cap the caller set (ChildParams.MaxFee).
	ErrFeeTooHigh = errors.New("fee above the maximum")
	// ErrDuplicateUtxo means an outpoint appears twice in the inputs of a builder.
	ErrDuplicateUtxo = errors.New("duplicate UTXO")
)

// ceilDiv returns ceil(a / b) for a >= 0 and b > 0.
func ceilDiv(a, b int64) int64 {
	return (a + b - 1) / b
}

// feeCeil returns ceil(vsize x rate x pct / 100) satoshis for a rate in sat/kvB, computed in
// integers: ceil(vsize x rate x pct / (1000 x 100)). The caller keeps vsize below
// MaxStandardVSize and the rate below MaxBaseFeeRate, so the product fits int64.
func feeCeil(vsize int, rateSatPerKvB, pct int64) int64 {
	return ceilDiv(int64(vsize)*rateSatPerKvB*pct, vbytesPerKvB*pctDivisor)
}

// feeAtRate returns ceil(vsize x rate) satoshis for a rate in sat/kvB.
func feeAtRate(vsize int, rateSatPerKvB int64) int64 {
	return ceilDiv(int64(vsize)*rateSatPerKvB, vbytesPerKvB)
}

// compareOutPoints is the total order of every UTXO list the builders sort: by transaction id
// as displayed (hex of the reversed hash, the order of chainhash.Hash.String), then by index.
func compareOutPoints(a, b wire.OutPoint) int {
	for i := chainhash.HashSize - 1; i >= 0; i-- {
		if c := cmp.Compare(a.Hash[i], b.Hash[i]); c != 0 {
			return c
		}
	}

	return cmp.Compare(a.Index, b.Index)
}

// addAmounts returns a+b, failing when the sum is above the supply.
func addAmounts(a, b int64) (int64, error) {
	if sum := a + b; sum >= 0 && sum <= maxSatoshi {
		return sum, nil
	}

	return 0, fmt.Errorf("%w: amounts total more than the supply of %d sat", ErrInvalidParams, maxSatoshi)
}
