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
	// ErrNoBridgeOutput means no output pays a bridge address.
	ErrNoBridgeOutput = fmt.Errorf("%w: no output to the bridge address", ErrInvalidDeposit)
	// ErrMultipleBridgeOutputs means more than one output pays a bridge address.
	ErrMultipleBridgeOutputs = fmt.Errorf("%w: more than one output to the bridge address", ErrInvalidDeposit)
	// ErrNoNote means no output carries a SKY note.
	ErrNoNote = fmt.Errorf("%w: no SKY note output", ErrInvalidDeposit)
	// ErrMultipleNotes means more than one output carries a SKY note.
	ErrMultipleNotes = fmt.Errorf("%w: more than one SKY note output", ErrInvalidDeposit)
	// ErrFeesExceedValue means the fees of the note are larger than the amount paid to the
	// bridge address.
	ErrFeesExceedValue = fmt.Errorf("%w: fees exceed the amount paid to the bridge address", ErrInvalidDeposit)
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
	// BridgedAmount is V minus the bridging fee and the operation fee, in satoshis.
	BridgedAmount int64
	// RefundScript is the script of the first input's prevout, where a refund goes. It is nil
	// when that script is not of a standard class (see IsStandardRefundScript) or was not given.
	RefundScript []byte
}

// ParseDeposit validates a transaction as a deposit.
//
// The transaction must have exactly one output that pays one of bridgeScripts (more than one
// script is accepted for the time a bridge address is being replaced) and exactly one output
// that carries a SKY note; an OP_RETURN that does not start with the SKY magic is ignored.
// The note must be valid (see DecodeNote), and its fees must not exceed the value of the bridge
// output. The bridged amount is that value minus the fees.
//
// firstPrevoutScript is the script of the output the first input spends. The caller fetches it,
// since a transaction does not carry it; pass nil when it is unknown. It becomes the refund
// script only when it is of a standard class.
//
// ParseDeposit checks the structure only. It does not check confirmations, that the inputs
// are not bridge UTXOs, minimum amounts, or that the destination chain exists.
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
		case looksLikeNote(out.PkScript):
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

	value := tx.TxOut[bridgeIdx].Value
	if value < 0 || uint64(value) < note.Fees() {
		return nil, fmt.Errorf("%w: %d sat paid, fees %d sat", ErrFeesExceedValue, value, note.Fees())
	}

	d := &Deposit{
		Note:          note,
		BridgeOutput:  bridgeIdx,
		NoteOutput:    noteIdx,
		Value:         value,
		BridgedAmount: value - int64(note.Fees()), //nolint:gosec // Fees() <= value, checked above
	}

	if IsStandardRefundScript(firstPrevoutScript) {
		d.RefundScript = slices.Clone(firstPrevoutScript)
	}

	return d, nil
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
