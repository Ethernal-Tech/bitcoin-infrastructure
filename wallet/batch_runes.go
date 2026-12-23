package wallet

import (
	"bytes"
	"encoding/binary"
	"fmt"

	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/runes"
)

// runeEntrySize is the least size of an input with runes in a record: its index and the amount.
const runeEntrySize = 1 + 16

// BatchRunes are the runes at the inputs of a batch. The signatures of Bitcoin do not cover them, so they
// are in the record: each validator fills them in from its own indexer, and the quorum on the record
// vouches for them.
type BatchRunes struct {
	// ID is the bridged rune.
	ID runes.RuneID
	// Amounts has one entry per input of Batch.Tx, zero for an input without the rune. At least one is
	// not zero.
	Amounts []runes.Uint128
}

func (r *BatchRunes) clone() *BatchRunes {
	if r == nil {
		return nil
	}

	return &BatchRunes{ID: r.ID, Amounts: append([]runes.Uint128(nil), r.Amounts...)}
}

// validateRunes checks that b leaves the rune where it has to be, as far as the record tells.
//
// Without runes at the inputs neither transaction may have a runestone. With them, b has a runestone that
// is not a cenotaph and neither etches nor mints; its pointer is an output of the bridging address; it has
// at most one edict per output, for this rune, to P2TR outputs of others. Running the allocation then gives
// each of these outputs exactly the amount of its edict, the pointer output the rest, and every other output
// nothing. cancel_b never has a runestone; runes at the fee inputs stay at the fee address with it.
func (b *Batch) validateRunes() error {
	if b.Cancel != nil {
		if stone, cenotaph := runes.Decipher(b.Cancel); stone != nil || cenotaph != nil {
			return fmt.Errorf("%w: cancel_b has a runestone", ErrInvalidBatch)
		}
	}

	stone, cenotaph := runes.Decipher(b.Tx)

	switch {
	case cenotaph != nil:
		return fmt.Errorf("%w: the runestone is a cenotaph (%s)", ErrInvalidBatch, cenotaph.Flaw)
	case b.Runes == nil && stone != nil:
		return fmt.Errorf("%w: a runestone without runes at the inputs", ErrInvalidBatch)
	case b.Runes == nil:
		return nil
	case len(b.Runes.Amounts) != len(b.Tx.TxIn):
		return fmt.Errorf("%w: b has %d inputs and %d rune amounts", ErrInvalidBatch, len(b.Tx.TxIn), len(b.Runes.Amounts))
	case b.Runes.ID.Block == 0:
		return fmt.Errorf("%w: rune id %s", ErrInvalidBatch, b.Runes.ID)
	}

	balances := make(map[wire.OutPoint]runes.Balances)
	feeBalances := make(map[wire.OutPoint]runes.Balances)

	for i, amount := range b.Runes.Amounts {
		if amount.IsZero() {
			continue
		}

		op := b.Tx.TxIn[i].PreviousOutPoint
		balances[op] = runes.Balances{b.Runes.ID: amount}

		if b.Groups[i] == GroupFee {
			feeBalances[op] = balances[op]
		}
	}

	switch {
	case len(balances) == 0:
		return fmt.Errorf("%w: no input has runes", ErrInvalidBatch)
	case stone == nil:
		return fmt.Errorf("%w: an input has runes and there is no runestone", ErrInvalidBatch)
	}

	if err := b.checkRunestone(stone); err != nil {
		return err
	}

	return b.checkAllocation(stone, balances, feeBalances)
}

func (b *Batch) checkRunestone(stone *runes.Runestone) error {
	if stone.Etching != nil || stone.Mint != nil {
		return fmt.Errorf("%w: the runestone etches or mints", ErrInvalidBatch)
	}

	// Decipher makes sure that the pointer is an output
	if stone.Pointer == nil || !bytes.Equal(b.Tx.TxOut[*stone.Pointer].PkScript, b.Bridge.pkScript) {
		return fmt.Errorf("%w: the pointer is not an output of the bridging address", ErrInvalidBatch)
	}

	seen := make([]bool, len(b.Tx.TxOut))

	for i, edict := range stone.Edicts {
		switch {
		case edict.ID != b.Runes.ID:
			return fmt.Errorf("%w: edict %d is for the rune %s", ErrInvalidBatch, i, edict.ID)
		case edict.Amount.IsZero():
			return fmt.Errorf("%w: edict %d has no amount, which means all", ErrInvalidBatch, i)
		case int(edict.Output) >= len(seen):
			return fmt.Errorf("%w: edict %d is for all outputs", ErrInvalidBatch, i)
		case seen[edict.Output]:
			return fmt.Errorf("%w: output %d has two edicts", ErrInvalidBatch, edict.Output)
		}

		script := b.Tx.TxOut[edict.Output].PkScript
		if !txscript.IsPayToTaproot(script) || bytes.Equal(script, b.Bridge.pkScript) || bytes.Equal(script, b.Fee.pkScript) {
			return fmt.Errorf("%w: edict %d is for output %d, which is not a P2TR output of a receiver",
				ErrInvalidBatch, i, edict.Output)
		}

		seen[edict.Output] = true
	}

	return nil
}

func (b *Batch) checkAllocation(stone *runes.Runestone, balances, feeBalances map[wire.OutPoint]runes.Balances) error {
	allocation, err := runes.Simulate(b.Tx, balances, runes.ChainEffects{})
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidBatch, err)
	}

	want := make([]runes.Uint128, len(b.Tx.TxOut))
	for _, edict := range stone.Edicts {
		want[edict.Output] = edict.Amount
	}

	for vout, balance := range allocation.Outputs {
		if got := balance[b.Runes.ID]; got != want[vout] && vout != int(*stone.Pointer) {
			return fmt.Errorf("%w: output %d gets %s of the rune instead of %s", ErrInvalidBatch, vout, got, want[vout])
		}
	}

	if len(allocation.Burned) > 0 {
		return fmt.Errorf("%w: b burns runes", ErrInvalidBatch)
	}

	if b.Cancel == nil || len(feeBalances) == 0 {
		return nil
	}

	if allocation, err = runes.Simulate(b.Cancel, feeBalances, runes.ChainEffects{}); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidBatch, err)
	}

	for vout, balance := range allocation.Outputs {
		if len(balance) > 0 && !bytes.Equal(b.Cancel.TxOut[vout].PkScript, b.Fee.pkScript) {
			return fmt.Errorf("%w: cancel_b moves runes away from the fee address", ErrInvalidBatch)
		}
	}

	if len(allocation.Burned) > 0 {
		return fmt.Errorf("%w: cancel_b burns runes", ErrInvalidBatch)
	}

	return nil
}

// write appends the runes to a record: the rune id (block, 8 bytes, and transaction, 4 bytes, little
// endian), the number of inputs with runes, and for each its index and the amount (16 bytes, little
// endian). The number and the indexes are CompactSize values.
func (r *BatchRunes) write(buf *bytes.Buffer) error {
	buf.Write(binary.LittleEndian.AppendUint32(binary.LittleEndian.AppendUint64(nil, r.ID.Block), r.ID.Tx))

	count := 0

	for _, amount := range r.Amounts {
		if !amount.IsZero() {
			count++
		}
	}

	if err := wire.WriteVarInt(buf, 0, uint64(count)); err != nil {
		return fmt.Errorf("write the number of rune inputs: %w", err)
	}

	for i, amount := range r.Amounts {
		if amount.IsZero() {
			continue
		}

		if err := wire.WriteVarInt(buf, 0, uint64(i)); err != nil {
			return fmt.Errorf("write a rune input: %w", err)
		}

		buf.Write(binary.LittleEndian.AppendUint64(binary.LittleEndian.AppendUint64(nil, amount.Lo), amount.Hi))
	}

	return nil
}

// readRunes accepts only what write produces: indexes in ascending order, no zero amount, at least one
// input.
func readRunes(r *recordReader, inputs int) (*BatchRunes, error) {
	raw, err := r.take(8 + 4)
	if err != nil {
		return nil, fmt.Errorf("%w: rune id: %w", ErrInvalidBatch, err)
	}

	result := &BatchRunes{
		ID:      runes.RuneID{Block: binary.LittleEndian.Uint64(raw), Tx: binary.LittleEndian.Uint32(raw[8:])},
		Amounts: make([]runes.Uint128, inputs),
	}

	count, err := r.count(runeEntrySize)
	if err != nil {
		return nil, fmt.Errorf("%w: number of rune inputs: %w", ErrInvalidBatch, err)
	}

	next := uint64(0)

	for range count {
		index, err := r.compactSize()
		if err != nil {
			return nil, fmt.Errorf("%w: rune input: %w", ErrInvalidBatch, err)
		}

		if index < next || index >= uint64(inputs) { //nolint:gosec // len is not negative
			return nil, fmt.Errorf("%w: rune input %d is not in order or not in b", ErrInvalidBatch, index)
		}

		next = index + 1

		raw, err := r.take(16)
		if err != nil {
			return nil, fmt.Errorf("%w: rune amount: %w", ErrInvalidBatch, err)
		}

		amount := runes.Uint128{Lo: binary.LittleEndian.Uint64(raw), Hi: binary.LittleEndian.Uint64(raw[8:])}
		if amount.IsZero() {
			return nil, fmt.Errorf("%w: rune input %d has no runes", ErrInvalidBatch, index)
		}

		result.Amounts[index] = amount
	}

	return result, nil
}
