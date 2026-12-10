package wallet

import (
	"bytes"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/btcsuite/btcd/wire/v2"
)

// ErrNotEnoughSignatures is wrapped by the error of an assembly that found fewer than k valid
// signatures for some input. More witnesses may fix it.
var ErrNotEnoughSignatures = errors.New("not enough valid signatures")

// SkippedSignature is a witness entry the assembly did not use.
type SkippedSignature struct {
	// Witness is the position of the witness in the slice passed to the assembly.
	Witness    int
	PubKey     XOnlyPubKey
	InputIndex uint16
	// Reason is one of the Skip* values.
	Reason string
}

// Reasons of a SkippedSignature.
const (
	SkipIndexOutOfRange = "input index out of range"
	SkipKeyNotInScript  = "key is not in the script of the input"
	SkipInvalidSig      = "signature does not verify"
)

// AssembleReport tells the relayer what the assembly saw.
type AssembleReport struct {
	// Valid is the number of distinct keys with a valid signature, per input of the assembled
	// transaction.
	Valid []int
	// Skipped lists the entries that were garbage: an index beyond every input of the batch, a
	// key outside the input's script, or a signature that does not verify. Entries addressed to
	// the other transaction of the batch (cancel_b's indexes while assembling b, and the other
	// way round) are not inspected and not listed, so a relayer needs the reports of both
	// assembly calls for the full picture. Witness is the position in the slice given to this
	// call; the set of skipped (key, input, reason) does not depend on the order of the slice.
	Skipped []SkippedSignature
}

// AssembleTxWitnesses builds the signed batch transaction b from the witnesses of any number of
// validators, in any order. Payment and fee witnesses may be mixed in one slice.
//
// For every input it takes the signatures made with a key of the input's script, verifies each
// against the sighash it computes itself, and drops those that do not verify, are for another
// input or come from a key outside the script, so a garbage witness or entry is skipped, not
// fatal. If one key sent several different valid signatures for an input, the lexicographically
// smallest is used. The valid signatures of the k lowest key positions are used, so the result
// does not depend on the order of the witnesses. The witness stack of each input is the multi_a
// stack: one item per script key in reverse key order (the signature or an empty item), the
// leaf script and the control block.
//
// It fails with ErrNotEnoughSignatures when an input has fewer than k valid signatures; the
// error lists every short input with its valid and required counts and the number of skipped
// entries. Use AssembleTxWitnessesWithReport to see which entries were skipped.
func AssembleTxWitnesses(batch *Batch, witnesses []*BitcoinKeyWitness) (*wire.MsgTx, error) {
	tx, _, err := AssembleTxWitnessesWithReport(batch, witnesses)

	return tx, err
}

// AssembleTxWitnessesWithReport is AssembleTxWitnesses that also returns the report. The report
// is returned with ErrNotEnoughSignatures too (and a nil transaction).
func AssembleTxWitnessesWithReport(
	batch *Batch, witnesses []*BitcoinKeyWitness,
) (*wire.MsgTx, *AssembleReport, error) {
	hashers, err := newBatchHashers(batch)
	if err != nil {
		return nil, nil, err
	}

	return hashers.assemble(witnesses, batch.Tx, 0)
}

// AssembleCancelWitnesses is AssembleTxWitnesses for cancel_b. The fee witnesses carry its
// signatures after those of b's fee inputs. It fails when the batch has no cancel_b.
func AssembleCancelWitnesses(batch *Batch, witnesses []*BitcoinKeyWitness) (*wire.MsgTx, error) {
	tx, _, err := AssembleCancelWitnessesWithReport(batch, witnesses)

	return tx, err
}

// AssembleCancelWitnessesWithReport is AssembleCancelWitnesses that also returns the report.
func AssembleCancelWitnessesWithReport(
	batch *Batch, witnesses []*BitcoinKeyWitness,
) (*wire.MsgTx, *AssembleReport, error) {
	hashers, err := newBatchHashers(batch)
	if err != nil {
		return nil, nil, err
	}

	if batch.Cancel == nil {
		return nil, nil, fmt.Errorf("%w: the batch has no cancel_b", ErrInvalidBatch)
	}

	return hashers.assemble(witnesses, batch.Cancel, len(batch.Tx.TxIn))
}

// assemble signs a copy of tx, whose inputs have the combined indexes offset, offset+1, ...
func (h *batchHashers) assemble(
	witnesses []*BitcoinKeyWitness, tx *wire.MsgTx, offset int,
) (*wire.MsgTx, *AssembleReport, error) {
	valid, report := h.validSignatures(witnesses, offset, offset+len(tx.TxIn))

	var short []string

	for i := range tx.TxIn {
		_, _, script := h.target(offset + i)
		report.Valid[i] = len(valid[offset+i])

		if report.Valid[i] < script.K() {
			short = append(short, fmt.Sprintf("input %d has %d, needs %d", offset+i, report.Valid[i], script.K()))
		}
	}

	if len(short) > 0 {
		return nil, report, fmt.Errorf("%w: %s; %d entries skipped",
			ErrNotEnoughSignatures, strings.Join(short, "; "), len(report.Skipped))
	}

	signed := tx.Copy()

	for i := range signed.TxIn {
		index := offset + i
		_, _, script := h.target(index)
		sigs := valid[index]

		positions := make([]int, 0, len(sigs))
		for position := range sigs {
			positions = append(positions, position)
		}

		sort.Ints(positions)

		chosen := make(map[int][]byte, script.K())
		for _, position := range positions[:script.K()] {
			chosen[position] = sigs[position]
		}

		stack, err := script.Witness(chosen)
		if err != nil {
			return nil, report, fmt.Errorf("input %d: %w", index, err)
		}

		signed.TxIn[i].Witness = stack
	}

	return signed, report, nil
}

// validSignatures returns, per combined input index in [from, to), the verified signatures keyed
// by the position of the signing key in the input's script. When a key has several valid
// signatures for an input, the lexicographically smallest is kept.
func (h *batchHashers) validSignatures(
	witnesses []*BitcoinKeyWitness, from, to int,
) (map[int]map[int][]byte, *AssembleReport) {
	valid := make(map[int]map[int][]byte)
	report := &AssembleReport{Valid: make([]int, to-from)}
	total := len(h.batch.Tx.TxIn)

	if h.batch.Cancel != nil {
		total += len(h.batch.Cancel.TxIn)
	}

	for wi, w := range witnesses {
		if w == nil {
			continue
		}

		for _, entry := range w.Signatures {
			index := int(entry.InputIndex)
			skip := func(reason string) {
				report.Skipped = append(report.Skipped,
					SkippedSignature{Witness: wi, PubKey: w.PubKey, InputIndex: entry.InputIndex, Reason: reason})
			}

			switch {
			case index >= total:
				skip(SkipIndexOutOfRange)

				continue
			case index < from || index >= to:
				continue
			}

			hasher, local, script := h.target(index)

			position := script.KeyIndex(w.PubKey)
			if position < 0 {
				skip(SkipKeyNotInScript)

				continue
			}

			// every entry is verified, even when a smaller valid signature of the key is known,
			// so the skipped set does not depend on the order of the witnesses
			if hasher.Verify(w.PubKey, entry.Signature[:], local, script) != nil {
				skip(SkipInvalidSig)

				continue
			}

			if known, ok := valid[index][position]; ok && bytes.Compare(entry.Signature[:], known) >= 0 {
				continue
			}

			if valid[index] == nil {
				valid[index] = make(map[int][]byte)
			}

			valid[index][position] = bytes.Clone(entry.Signature[:])
		}
	}

	return valid, report
}
