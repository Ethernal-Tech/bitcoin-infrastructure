package wallet

import (
	"errors"
	"fmt"
	"sort"

	"github.com/btcsuite/btcd/wire/v2"
)

// ErrNotEnoughSignatures is wrapped by the error of an assembly that found fewer than k valid
// signatures for some input. More witnesses may fix it.
var ErrNotEnoughSignatures = errors.New("not enough valid signatures")

// AssembleTxWitnesses builds the signed batch transaction b from the witnesses of any number of
// validators, in any order. Payment and fee witnesses may be mixed in one slice.
//
// For every input it takes the signatures made with a key of the input's script, verifies each
// against the sighash it computes itself, and drops those that do not verify, are for another
// input or come from a key outside the script, so a garbage witness or entry is skipped, not
// fatal. The k valid signatures of the lowest key positions are used, so the result does not
// depend on the order of the witnesses. The witness stack of each input is the multi_a stack:
// one item per script key in reverse key order (the signature or an empty item), the leaf
// script and the control block.
//
// It fails with ErrNotEnoughSignatures when an input has fewer than k valid signatures.
func AssembleTxWitnesses(batch *Batch, witnesses []*BitcoinKeyWitness) (*wire.MsgTx, error) {
	hashers, err := newBatchHashers(batch)
	if err != nil {
		return nil, err
	}

	return hashers.assemble(witnesses, batch.Tx, 0)
}

// AssembleCancelWitnesses is AssembleTxWitnesses for cancel_b. The fee witnesses carry its
// signatures after those of b's fee inputs. It fails when the batch has no cancel_b.
func AssembleCancelWitnesses(batch *Batch, witnesses []*BitcoinKeyWitness) (*wire.MsgTx, error) {
	hashers, err := newBatchHashers(batch)
	if err != nil {
		return nil, err
	}

	if batch.Cancel == nil {
		return nil, fmt.Errorf("%w: the batch has no cancel_b", ErrInvalidBatch)
	}

	return hashers.assemble(witnesses, batch.Cancel, len(batch.Tx.TxIn))
}

// assemble signs a copy of tx, whose inputs have the combined indexes offset, offset+1, ...
func (h *batchHashers) assemble(witnesses []*BitcoinKeyWitness, tx *wire.MsgTx, offset int) (*wire.MsgTx, error) {
	valid := h.validSignatures(witnesses, offset, offset+len(tx.TxIn))
	signed := tx.Copy()

	for i := range signed.TxIn {
		index := offset + i
		_, _, script := h.target(index)
		sigs := valid[index]

		if len(sigs) < script.K() {
			return nil, fmt.Errorf("%w: input %d has %d, needs %d",
				ErrNotEnoughSignatures, index, len(sigs), script.K())
		}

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
			return nil, fmt.Errorf("input %d: %w", index, err)
		}

		signed.TxIn[i].Witness = stack
	}

	return signed, nil
}

// validSignatures returns, per combined input index in [from, to), the verified signatures keyed
// by the position of the signing key in the input's script. The first valid signature of a key
// for an input wins.
func (h *batchHashers) validSignatures(witnesses []*BitcoinKeyWitness, from, to int) map[int]map[int][]byte {
	valid := make(map[int]map[int][]byte)

	for _, w := range witnesses {
		if w == nil {
			continue
		}

		for _, entry := range w.Signatures {
			index := int(entry.InputIndex)
			if index < from || index >= to {
				continue
			}

			hasher, local, script := h.target(index)

			position := script.KeyIndex(w.PubKey)
			if position < 0 {
				continue
			}

			if _, done := valid[index][position]; done {
				continue
			}

			if hasher.Verify(w.PubKey, entry.Signature[:], local, script) != nil {
				continue
			}

			if valid[index] == nil {
				valid[index] = make(map[int][]byte)
			}

			valid[index][position] = entry.Signature[:]
		}
	}

	return valid
}
