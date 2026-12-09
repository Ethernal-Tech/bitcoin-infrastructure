package sendtx

import (
	"bytes"
	"errors"
	"fmt"
	"slices"

	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// Reasons ParseDeposit refuses a transaction. Each wraps ErrInvalidDeposit.
var (
	// ErrInvalidDeposit is the root of every error of ParseDeposit.
	ErrInvalidDeposit = errors.New("invalid deposit")
	// ErrNothingToBridge means the fees of the note are not less than the amount paid to the
	// bridge address, so nothing would be bridged.
	ErrNothingToBridge = fmt.Errorf("%w: fees leave nothing to bridge", ErrInvalidDeposit)
	// ErrNoBridgeOutput means no output pays a bridge address.
	ErrNoBridgeOutput = fmt.Errorf("%w: no output to the bridge address", ErrInvalidDeposit)
	// ErrMultipleBridgeOutputs means more than one output pays a bridge address.
	ErrMultipleBridgeOutputs = fmt.Errorf("%w: more than one output to the bridge address", ErrInvalidDeposit)
	// ErrNoNote means no output carries a SKY note.
	ErrNoNote = fmt.Errorf("%w: no SKY note output", ErrInvalidDeposit)
	// ErrMultipleNotes means more than one output carries a SKY note.
	ErrMultipleNotes = fmt.Errorf("%w: more than one SKY note output", ErrInvalidDeposit)
	// ErrFeesExceedValue means the fees of the note are larger than the amount paid to the
	// bridge address. It is a kind of ErrNothingToBridge.
	ErrFeesExceedValue = fmt.Errorf("%w: fees exceed the amount paid to the bridge address", ErrNothingToBridge)
)

// Deposit is a valid deposit transaction as the oracle sees it.
type Deposit struct {
	// Note is the decoded SKY note.
	Note *Note
	// BridgeOutput is the index of the output that pays the bridge address.
	BridgeOutput int
	// NoteOutput is the index of the output that carries the note.
	NoteOutput int
	// Value is V, the satoshis paid to the bridge address: the bridged amount plus both fees.
	Value int64
	// BridgedAmount is V minus the bridging fee and the operation fee, in satoshis; always
	// positive.
	BridgedAmount int64
	// RefundScript is the script of the first input's prevout, where a refund goes. It is nil
	// when that script is not of a standard class (see IsStandardRefundScript) or was not given.
	RefundScript []byte
}

// ParseDeposit validates a transaction as a deposit.
//
// The transaction must have exactly one output that pays one of bridgeScripts (more than one
// script is accepted for the time a bridge address is being replaced) and exactly one output
// that carries a SKY note. Every OP_RETURN output that contains the SKY magic anywhere counts
// as a note (see IsNoteCandidate); an OP_RETURN without the magic is ignored.
// The note must be valid (see DecodeNote), and its fees must not exceed the value of the bridge
// output. The bridged amount is that value minus the fees.
//
// firstPrevoutScript is the script of the output the first input spends. The caller fetches it,
// since a transaction does not carry it; pass nil when it is unknown. It becomes the refund
// script only when it is of a standard class.
//
// ParseDeposit checks the structure only. The caller still has to check the confirmations, that
// the inputs are not bridge UTXOs, that the destination chain exists and that the receiver
// encoding is the one that chain uses, the minimum amount, and the minimum bridging and
// operation fees.
func ParseDeposit(tx *wire.MsgTx, bridgeScripts [][]byte, firstPrevoutScript []byte) (*Deposit, error) {
	if tx == nil || len(tx.TxIn) == 0 {
		return nil, fmt.Errorf("%w: transaction has no inputs", ErrInvalidDeposit)
	}

	bridgeIdx, noteIdx := -1, -1

	for i, out := range tx.TxOut {
		switch {
		case isBridgeScript(out.PkScript, bridgeScripts):
			if bridgeIdx >= 0 {
				return nil, ErrMultipleBridgeOutputs
			}

			bridgeIdx = i
		case IsNoteCandidate(out.PkScript):
			if noteIdx >= 0 {
				return nil, ErrMultipleNotes
			}

			noteIdx = i
		}
	}

	if bridgeIdx < 0 {
		return nil, ErrNoBridgeOutput
	}

	if noteIdx < 0 {
		return nil, ErrNoNote
	}

	note, err := ParseNoteScript(tx.TxOut[noteIdx].PkScript)
	if err != nil {
		return nil, fmt.Errorf("%w: output %d: %w", ErrInvalidDeposit, noteIdx, err)
	}

	value, fees := tx.TxOut[bridgeIdx].Value, note.fees()

	switch {
	case value < 0 || uint64(value) < fees:
		return nil, fmt.Errorf("%w: %d sat paid, fees %d sat", ErrFeesExceedValue, value, fees)
	case uint64(value) == fees:
		return nil, fmt.Errorf("%w: %d sat paid, fees %d sat", ErrNothingToBridge, value, fees)
	}

	d := &Deposit{
		Note:          note,
		BridgeOutput:  bridgeIdx,
		NoteOutput:    noteIdx,
		Value:         value,
		BridgedAmount: value - int64(fees), //nolint:gosec // fees < value, checked above
		RefundScript:  standardScript(firstPrevoutScript),
	}

	return d, nil
}

// ErrPrevTxMismatch means the transaction given to RefundScript is not the one the first input
// of the deposit spends.
var ErrPrevTxMismatch = errors.New("previous transaction does not match the first input")

// RefundScript returns the script a refund of the deposit tx goes to: the script of the output
// the first input spends, taken from prevTx. It is for deposits ParseDeposit rejected as well.
// prevTx must be the transaction the first input spends and have that output, or an error
// wrapping ErrPrevTxMismatch is returned. The result is nil, without an error, when the
// script is not of a standard class (see IsStandardRefundScript).
func RefundScript(tx, prevTx *wire.MsgTx) ([]byte, error) {
	if tx == nil || len(tx.TxIn) == 0 || prevTx == nil {
		return nil, fmt.Errorf("%w: missing transaction or input", ErrPrevTxMismatch)
	}

	op := tx.TxIn[0].PreviousOutPoint
	if prevTx.TxHash() != op.Hash || int64(op.Index) >= int64(len(prevTx.TxOut)) {
		return nil, fmt.Errorf("%w: %s", ErrPrevTxMismatch, op)
	}

	return standardScript(prevTx.TxOut[op.Index].PkScript), nil
}

// standardScript returns a copy of the script when it is a standard refund class, else nil.
func standardScript(script []byte) []byte {
	if !IsStandardRefundScript(script) {
		return nil
	}

	return slices.Clone(script)
}

func isBridgeScript(script []byte, bridgeScripts [][]byte) bool {
	return len(script) > 0 && slices.ContainsFunc(bridgeScripts, func(b []byte) bool {
		return len(b) > 0 && bytes.Equal(b, script)
	})
}

// IsStandardRefundScript reports whether a script is one a refund can be paid to: P2PKH, P2SH,
// P2WPKH, P2WSH or P2TR, the classes that have an address. Bare public key, bare multisig,
// data carrier, anchor and unknown scripts are not.
func IsStandardRefundScript(script []byte) bool {
	return txscript.IsPayToPubKeyHash(script) ||
		txscript.IsPayToScriptHash(script) ||
		txscript.IsPayToWitnessPubKeyHash(script) ||
		txscript.IsPayToWitnessScriptHash(script) ||
		txscript.IsPayToTaproot(script)
}
