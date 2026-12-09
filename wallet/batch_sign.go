package wallet

import (
	"fmt"

	"github.com/btcsuite/btcd/wire/v2"
)

// batchHashers holds the BIP341 hashers of b and cancel_b and maps the combined input index
// space (b's inputs, then cancel_b's) to them. Build it with newBatchHashers.
type batchHashers struct {
	batch  *Batch
	b      *SigHasher
	cancel *SigHasher // nil without cancel_b
}

// newBatchHashers validates the batch and prepares the sighash computation of every input: the
// prevouts of b are its amounts with the script of each input's group, the prevouts of cancel_b
// are the amounts of b's fee inputs with the fee script.
func newBatchHashers(batch *Batch) (*batchHashers, error) {
	if err := batch.Validate(); err != nil {
		return nil, err
	}

	prevouts := make([]*wire.TxOut, len(batch.Tx.TxIn))

	for i, amount := range batch.Amounts {
		prevouts[i] = wire.NewTxOut(amount, batch.scriptOf(batch.Groups[i]).pkScript)
	}

	b, err := NewSigHasher(batch.Tx, prevouts)
	if err != nil {
		return nil, fmt.Errorf("hash b: %w", err)
	}

	// the hashers own a private copy, so later changes to the caller's batch cannot affect them
	h := &batchHashers{batch: batch.clone(), b: b}

	if batch.Cancel == nil {
		return h, nil
	}

	feeInputs := batch.feeInputIndexes()
	cancelPrevouts := make([]*wire.TxOut, len(feeInputs))

	for j, i := range feeInputs {
		cancelPrevouts[j] = wire.NewTxOut(batch.Amounts[i], batch.Fee.pkScript)
	}

	if h.cancel, err = NewSigHasher(batch.Cancel, cancelPrevouts); err != nil {
		return nil, fmt.Errorf("hash cancel_b: %w", err)
	}

	return h, nil
}

func (b *Batch) scriptOf(g InputGroup) *MultiATaprootScript {
	if g == GroupFee {
		return b.Fee
	}

	return b.Bridge
}

// target returns the hasher, the input index inside its transaction and the script of the input
// at combined index. The index must be below inputCount.
func (h *batchHashers) target(index int) (*SigHasher, int, *MultiATaprootScript) {
	if index < len(h.batch.Tx.TxIn) {
		return h.b, index, h.batch.scriptOf(h.batch.Groups[index])
	}

	return h.cancel, index - len(h.batch.Tx.TxIn), h.batch.Fee
}

// groupIndexes returns the combined indexes a key of the group signs, ascending: the inputs of
// b in the group and, for the fee group, every input of cancel_b.
func (h *batchHashers) groupIndexes(g InputGroup) []int {
	var out []int

	for i, group := range h.batch.Groups {
		if group == g {
			out = append(out, i)
		}
	}

	if g == GroupFee && h.batch.Cancel != nil {
		for j := range h.batch.Cancel.TxIn {
			out = append(out, len(h.batch.Tx.TxIn)+j)
		}
	}

	return out
}
