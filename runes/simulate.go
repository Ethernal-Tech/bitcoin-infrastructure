package runes

import (
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// ErrSupplyOverflow is returned when the runes of a transaction do not fit 128 bits. The protocol keeps
// every supply below that, so the given balances are wrong.
var ErrSupplyOverflow = errors.New("the amount of a rune overflows 128 bits")

// Balances are amounts of runes. An amount is never 0.
type Balances map[RuneID]Uint128

func (b Balances) add(id RuneID, amount Uint128) error {
	if amount.IsZero() {
		return nil
	}

	sum, fits := b[id].Add(amount)
	if !fits {
		return fmt.Errorf("%w: %s", ErrSupplyOverflow, id)
	}

	b[id] = sum

	return nil
}

// ChainEffects are the runes that a transaction creates. Whether an etching or a mint succeeds depends
// on the state of the chain (is the name free and committed to, is the mint open), not only on the
// transaction, so the caller has to know it. The zero value means that neither succeeds.
type ChainEffects struct {
	// Etched is the id of the rune that the transaction etches.
	Etched *RuneID
	// Minted is the amount that the mint of the transaction gives.
	Minted Uint128
}

// Allocation is where the runes of a transaction go.
type Allocation struct {
	// Outputs has the runes of each output of the transaction; nil for an output without runes.
	Outputs []Balances
	Burned  Balances
	// Runestone and Cenotaph are the message that was applied. Both are nil when there is none.
	Runestone *Runestone
	Cenotaph  *Cenotaph
}

// Simulate returns where the runes of the inputs go, as ord indexes the transaction. An input that has
// no entry in inputs is taken to hold no runes: the caller must know the runes of every input that can
// hold those it cares about, because a runestone may claim more than there is.
func Simulate(tx *wire.MsgTx, inputs map[wire.OutPoint]Balances, effects ChainEffects) (*Allocation, error) {
	stone, cenotaph := Decipher(tx)

	unallocated, err := collect(tx, inputs, stone, cenotaph, effects)
	if err != nil {
		return nil, err
	}

	result := &Allocation{
		Outputs:   make([]Balances, len(tx.TxOut)),
		Burned:    Balances{},
		Runestone: stone,
		Cenotaph:  cenotaph,
	}

	if cenotaph != nil {
		result.Burned = unallocated

		return result, nil
	}

	alloc := newAllocator(tx, unallocated, result)

	if stone != nil {
		for _, edict := range stone.Edicts {
			if edict.ID == (RuneID{}) {
				if effects.Etched == nil {
					continue
				}

				edict.ID = *effects.Etched
			}

			if err := alloc.apply(edict); err != nil {
				return nil, err
			}
		}
	}

	return result, alloc.finish(stone)
}

// collect returns the runes that the transaction has to give away.
func collect(
	tx *wire.MsgTx, inputs map[wire.OutPoint]Balances, stone *Runestone, cenotaph *Cenotaph, effects ChainEffects,
) (Balances, error) {
	unallocated := Balances{}

	for _, in := range tx.TxIn {
		for id, amount := range inputs[in.PreviousOutPoint] {
			if err := unallocated.add(id, amount); err != nil {
				return nil, err
			}
		}
	}

	var mint *RuneID

	switch {
	case cenotaph != nil:
		mint = cenotaph.Mint
	case stone != nil:
		mint = stone.Mint

		if stone.Etching != nil && effects.Etched != nil {
			if err := unallocated.add(*effects.Etched, orZero(stone.Etching.Premine)); err != nil {
				return nil, err
			}
		}
	}

	if mint != nil {
		if err := unallocated.add(*mint, effects.Minted); err != nil {
			return nil, err
		}
	}

	return unallocated, nil
}

// allocator moves runes from unallocated to the outputs of result.
type allocator struct {
	unallocated Balances
	result      *Allocation
	// burns tells which outputs are an OP_RETURN: runes that go there are burned.
	burns []bool
	// spendable are the other outputs.
	spendable []int
	// toEach is what every spendable output gets besides what result has. Edicts that give the same
	// amount to each output are summed here, so that many of them in a transaction with many outputs
	// do not take a step for every pair.
	toEach Balances
}

func newAllocator(tx *wire.MsgTx, unallocated Balances, result *Allocation) *allocator {
	a := &allocator{
		unallocated: unallocated,
		result:      result,
		burns:       make([]bool, len(tx.TxOut)),
		toEach:      Balances{},
	}

	for i, out := range tx.TxOut {
		if len(out.PkScript) > 0 && out.PkScript[0] == txscript.OP_RETURN {
			a.burns[i] = true
		} else {
			a.spendable = append(a.spendable, i)
		}
	}

	return a
}

func (a *allocator) apply(edict Edict) error {
	if int(edict.Output) < len(a.burns) {
		amount := edict.Amount
		if amount.IsZero() {
			amount = a.unallocated[edict.ID]
		}

		return a.give(int(edict.Output), edict.ID, amount)
	}

	balance, outputs := a.unallocated[edict.ID], uint64(len(a.spendable))
	if balance.IsZero() || outputs == 0 {
		return nil
	}

	each, extra := edict.Amount, uint64(0)
	if each.IsZero() {
		each, extra = balance.quoRem(outputs)
	}

	// there is enough for every output; the first ones get what does not divide
	if total, fits := each.Mul(NewUint128(outputs)); fits && total.Cmp(balance) <= 0 {
		if err := a.toEach.add(edict.ID, each); err != nil {
			return err
		}

		a.take(edict.ID, total)

		for _, output := range a.spendable[:extra] {
			if err := a.give(output, edict.ID, NewUint128(1)); err != nil {
				return err
			}
		}

		return nil
	}

	// the first outputs use the balance up
	for _, output := range a.spendable {
		if a.unallocated[edict.ID].IsZero() {
			break
		}

		if err := a.give(output, edict.ID, each); err != nil {
			return err
		}
	}

	return nil
}

// give moves amount, or what is left when that is less, to the output.
func (a *allocator) give(output int, id RuneID, amount Uint128) error {
	if balance := a.unallocated[id]; amount.Cmp(balance) > 0 {
		amount = balance
	}

	a.take(id, amount)

	return a.put(output, id, amount)
}

// take removes amount, which is at most the balance.
func (a *allocator) take(id RuneID, amount Uint128) {
	left, _ := a.unallocated[id].Sub(amount)
	if left.IsZero() {
		delete(a.unallocated, id)
	} else {
		a.unallocated[id] = left
	}
}

func (a *allocator) put(output int, id RuneID, amount Uint128) error {
	if a.burns[output] {
		return a.result.Burned.add(id, amount)
	}

	if amount.IsZero() {
		return nil
	}

	if a.result.Outputs[output] == nil {
		a.result.Outputs[output] = Balances{}
	}

	return a.result.Outputs[output].add(id, amount)
}

// finish gives what the edicts left to the pointer or to the first spendable output, or burns it when
// there is neither.
func (a *allocator) finish(stone *Runestone) error {
	for id, amount := range a.toEach {
		for _, output := range a.spendable {
			if err := a.put(output, id, amount); err != nil {
				return err
			}
		}
	}

	rest := -1

	switch {
	case stone != nil && stone.Pointer != nil:
		rest = int(*stone.Pointer)
	case len(a.spendable) > 0:
		rest = a.spendable[0]
	}

	for id, amount := range a.unallocated {
		if rest < 0 {
			if err := a.result.Burned.add(id, amount); err != nil {
				return err
			}
		} else if err := a.put(rest, id, amount); err != nil {
			return err
		}
	}

	return nil
}
