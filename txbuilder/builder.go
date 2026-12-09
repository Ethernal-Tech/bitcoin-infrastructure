package txbuilder

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/btcsuite/btcd/wire/v2"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
)

// MinFeeRate is the lowest fee rate Build uses, in sat/vB. A lower rate (the estimate of a quiet
// network can be below 1) would be below the relay minimum of most nodes.
const MinFeeRate provider.FeeRate = 1

// maxSatoshi is the Bitcoin supply cap in satoshis, the largest value any amount can have.
const maxSatoshi = 21_000_000 * 100_000_000

// milliPerSat converts between satoshis and milli-satoshis, the unit fee rates are applied in.
const milliPerSat = 1000

var (
	// ErrInsufficientFunds means the candidate inputs cannot pay the outputs and the fee.
	ErrInsufficientFunds = errors.New("insufficient funds")
	// ErrDustOutput means a fixed output is below the dust threshold of its script.
	ErrDustOutput = errors.New("output below dust threshold")
	// ErrFeeRateTooHigh means the fee rate is above the allowed maximum (Params.MaxFeeRate).
	ErrFeeRateTooHigh = errors.New("fee rate above the maximum")
	// ErrTooLarge means the transaction would exceed the standard size limit.
	ErrTooLarge = errors.New("transaction exceeds the standard size")
)

// Input is a candidate input: an output the sender owns and the script that locks it.
type Input struct {
	Utxo     provider.Utxo
	PkScript []byte
}

// Output is an output of the transaction.
type Output struct {
	PkScript []byte
	// Value is the amount in satoshis (0 for a data carrier output).
	Value int64
}

// Params are the inputs of Build.
type Params struct {
	// Candidates are the outputs that may be spent. Unconfirmed ones are used only when
	// AllowUnconfirmed is set.
	Candidates       []Input
	AllowUnconfirmed bool
	// Outputs are the outputs the transaction must have, in order. Change, if any, follows them.
	Outputs []Output
	// ChangeScript receives the change.
	ChangeScript []byte
	// FeeRate is the rate in sat/vB; MinFeeRate is used when it is lower.
	FeeRate provider.FeeRate
	// MaxFeeRate is the highest rate Build uses, so that a wrong or hostile estimate cannot
	// drain the inputs into the fee. It bounds the rate after the MinFeeRate floor, so a
	// maximum below MinFeeRate refuses every transaction. provider.DefaultMaxFeeRate when zero.
	MaxFeeRate provider.FeeRate
}

// Result is a transaction plan.
type Result struct {
	// Inputs are the chosen inputs, in the order they appear in the transaction.
	Inputs []Input
	// Outputs are Params.Outputs followed by the change output when there is one.
	Outputs []Output
	// ChangeIndex is the index of the change output in Outputs, or -1 when the change was
	// below the dust threshold and went to the fee instead.
	ChangeIndex int
	// Fee is what the transaction pays, in satoshis: inputs minus outputs. It is at least
	// the estimated size times the fee rate and includes any dust change given up.
	Fee int64
	// VSize is the estimated virtual size, in vbytes, of the signed transaction.
	VSize int
}

// Build chooses inputs for the outputs, adds a change output and fixes the fee.
//
// Inputs are taken largest first until the rest of the value covers the outputs and the fee of
// a transaction with a change output. If the change would be below the dust threshold of
// ChangeScript no change output is made and the difference goes to the fee (it is smaller
// than the dust threshold plus the fee of a change output). Fixed outputs below their dust
// threshold are refused, so are fees that do not fit the inputs: nothing underflows.
func Build(p Params) (*Result, error) {
	if err := validate(p); err != nil {
		return nil, err
	}

	milli, err := rateMilli(max(p.FeeRate, MinFeeRate))
	if err != nil {
		return nil, err
	}

	var target int64

	outScripts := make([][]byte, 0, len(p.Outputs))

	for _, o := range p.Outputs {
		target += o.Value
		if target > maxSatoshi {
			return nil, fmt.Errorf("outputs total more than the supply of %d sat", maxSatoshi)
		}

		outScripts = append(outScripts, o.PkScript)
	}

	changeDust := max(DustThreshold(p.ChangeScript), 1)
	sz := newSizer(outScripts)

	var (
		chosen []Input
		sum    int64
	)

	for _, c := range usable(p) {
		chosen = append(chosen, c)
		sum += c.Utxo.Value

		if sum > maxSatoshi {
			return nil, fmt.Errorf("candidates hold more than the supply of %d sat", maxSatoshi)
		}

		if err := sz.addInput(c.PkScript); err != nil {
			return nil, err
		}

		sizeNoChange := sz.vsize(nil)
		if sizeNoChange > MaxStandardVSize {
			return nil, ErrTooLarge
		}

		sizeChange := sz.vsize(p.ChangeScript)
		feeWith := feeFor(sizeChange, milli)

		if sum-target-feeWith >= changeDust {
			// Giving up a change this large to the fee would be a loss, so a plan whose change
			// output makes it non-standard fails instead.
			if sizeChange > MaxStandardVSize {
				return nil, ErrTooLarge
			}

			return plan(chosen, p, sum-target-feeWith, feeWith, sizeChange), nil
		}

		if sum-target >= feeFor(sizeNoChange, milli) {
			return plan(chosen, p, 0, sum-target, sizeNoChange), nil
		}
	}

	return nil, fmt.Errorf("%w: have %d sat, need %d sat plus fee", ErrInsufficientFunds, sum, target)
}

// rateNoise is the relative distance from a whole number of milli-satoshis below which rateMilli
// takes a rate as that number: 2.007 sat/vB is 2007.0000000000002 milli-sat/vB in float64.
const rateNoise = 1e-12

// rateMilli converts a fee rate to milli-satoshis per vbyte, the integer unit the fee is
// computed in, rounding up so the fee never undershoots the rate (1.2344 sat/vB is 1235). A
// product within rateNoise of a whole number is float noise, not a fraction, and is not rounded up.
func rateMilli(rate provider.FeeRate) (int64, error) {
	v := float64(rate) * milliPerSat
	if r := math.Round(v); math.Abs(v-r) <= r*rateNoise {
		v = r
	} else {
		v = math.Ceil(v)
	}

	if v > math.MaxInt64/(MaxStandardVSize+1) { // also true for +Inf, never reached after validate
		return 0, fmt.Errorf("%w: %v sat/vB", ErrFeeRateTooHigh, float64(rate))
	}

	return int64(v), nil
}

func plan(chosen []Input, p Params, change, fee int64, size int) *Result {
	outs := slices.Clone(p.Outputs)
	idx := -1

	if change > 0 {
		idx = len(outs)
		outs = append(outs, Output{PkScript: p.ChangeScript, Value: change})
	}

	return &Result{Inputs: chosen, Outputs: outs, ChangeIndex: idx, Fee: fee, VSize: size}
}

// feeFor returns ceil(vsize * rate) in satoshis for a rate in milli-satoshis per vbyte. The
// rate was bounded by rateMilli and vsize by MaxStandardVSize, so the product cannot overflow.
func feeFor(size int, milli int64) int64 {
	return (int64(size)*milli + milliPerSat - 1) / milliPerSat
}

func validate(p Params) error {
	if len(p.Outputs) == 0 {
		return errors.New("no outputs")
	}

	if len(p.ChangeScript) == 0 {
		return errors.New("change script is empty")
	}

	if p.FeeRate < 0 || math.IsNaN(float64(p.FeeRate)) || p.MaxFeeRate < 0 || math.IsNaN(float64(p.MaxFeeRate)) {
		return fmt.Errorf("invalid fee rate %v (maximum %v)", float64(p.FeeRate), float64(p.MaxFeeRate))
	}

	maxRate := p.MaxFeeRate
	if maxRate == 0 {
		maxRate = provider.DefaultMaxFeeRate
	}

	// Compare the rate Build uses, after the MinFeeRate floor, so that the maximum holds for the
	// transaction itself: a maximum below the floor admits nothing.
	if p.FeeRate < MinFeeRate && MinFeeRate > maxRate {
		return fmt.Errorf("%w: %v sat/vB is raised to the minimum %v, above the maximum %v",
			ErrFeeRateTooHigh, float64(p.FeeRate), float64(MinFeeRate), float64(maxRate))
	}

	if p.FeeRate > maxRate {
		return fmt.Errorf("%w: %v sat/vB, maximum %v", ErrFeeRateTooHigh, float64(p.FeeRate), float64(maxRate))
	}

	if len(p.Outputs) > MaxStandardVSize/OutputVSize(nil) {
		return ErrTooLarge
	}

	for i, o := range p.Outputs {
		if len(o.PkScript) == 0 {
			return fmt.Errorf("output %d: empty script", i)
		}

		if o.Value < 0 || o.Value > maxSatoshi {
			return fmt.Errorf("output %d: invalid value %d", i, o.Value)
		}

		if o.Value < DustThreshold(o.PkScript) {
			return fmt.Errorf("%w: output %d has %d sat, below %d", ErrDustOutput, i, o.Value, DustThreshold(o.PkScript))
		}

		if IsOpReturn(o.PkScript) && o.Value != 0 {
			return fmt.Errorf("output %d: data carrier output must have value 0", i)
		}
	}

	for i, c := range p.Candidates {
		if c.Utxo.Value < 0 || c.Utxo.Value > maxSatoshi {
			return fmt.Errorf("candidate %d: invalid value %d", i, c.Utxo.Value)
		}
	}

	return nil
}

// usable returns the candidates to spend, without duplicates and, unless allowed, without
// unconfirmed ones, largest first (ties by outpoint, so the choice is deterministic).
func usable(p Params) []Input {
	seen := make(map[wire.OutPoint]struct{}, len(p.Candidates))
	out := make([]Input, 0, len(p.Candidates))

	for _, c := range p.Candidates {
		if !c.Utxo.Confirmed && !p.AllowUnconfirmed {
			continue
		}

		if _, dup := seen[c.Utxo.OutPoint]; dup {
			continue
		}

		seen[c.Utxo.OutPoint] = struct{}{}

		out = append(out, c)
	}

	slices.SortFunc(out, func(a, b Input) int {
		if c := cmp.Compare(b.Utxo.Value, a.Utxo.Value); c != 0 {
			return c
		}

		if c := cmp.Compare(a.Utxo.OutPoint.Hash.String(), b.Utxo.OutPoint.Hash.String()); c != 0 {
			return c
		}

		return cmp.Compare(a.Utxo.OutPoint.Index, b.Utxo.OutPoint.Index)
	})

	return out
}
