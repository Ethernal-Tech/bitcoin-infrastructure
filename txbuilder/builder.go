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
	Candidates []Input
	// Required are inputs that are spent whatever their value, before the candidates. The caller answers
	// for those that are unconfirmed.
	Required         []Input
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
// Required inputs are all spent. Then inputs are taken largest first until the rest of the value covers
// the outputs and the fee of a transaction with a change output. If the change would be below the dust
// threshold of ChangeScript no change output is made and the difference goes to the fee (it is smaller
// than the dust threshold plus the fee of a change output). Fixed outputs below their dust
// threshold are refused, so are fees that do not fit the inputs: nothing underflows.
func Build(p Params) (*Result, error) {
	if err := validate(p); err != nil {
		return nil, err
	}

	rate := max(p.FeeRate, MinFeeRate)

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

	for i, c := range append(slices.Clone(p.Required), usable(p)...) {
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

		if i+1 < len(p.Required) {
			continue
		}

		sizeChange := sz.vsize(p.ChangeScript)
		feeWith := feeFor(sizeChange, rate)

		if sum-target-feeWith >= changeDust {
			// Giving up a change this large to the fee would be a loss, so a plan whose change
			// output makes it non-standard fails instead.
			if sizeChange > MaxStandardVSize {
				return nil, ErrTooLarge
			}

			return plan(chosen, p, sum-target-feeWith, feeWith, sizeChange), nil
		}

		if sum-target >= feeFor(sizeNoChange, rate) {
			return plan(chosen, p, 0, sum-target, sizeNoChange), nil
		}
	}

	return nil, fmt.Errorf("%w: have %d sat, need %d sat plus fee", ErrInsufficientFunds, sum, target)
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

// feeNoise is the relative distance from a whole number of satoshis below which feeFor takes a
// fee as that number: 110 vB at 1.1 sat/vB is 121.00000000000001 sat in float64.
const feeNoise = 1e-12

// feeFor returns ceil(vsize * rate) in satoshis. The rate is not rounded to any unit first, so
// the fee is never below the rate and, as feeFor never decreases when the rate grows, never
// above the fee at Params.MaxFeeRate. A product within feeNoise of a whole number is float noise,
// not a fraction, and is not rounded up. A fee above the supply is returned as maxSatoshi+1,
// which no inputs can pay.
func feeFor(size int, rate provider.FeeRate) int64 {
	v := float64(size) * float64(rate)
	if v > maxSatoshi { // also true for +Inf
		return maxSatoshi + 1
	}

	if r := math.Round(v); math.Abs(v-r) <= r*feeNoise {
		return int64(r)
	}

	return int64(math.Ceil(v))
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

	required := make(map[wire.OutPoint]struct{}, len(p.Required))

	for i, r := range p.Required {
		if _, dup := required[r.Utxo.OutPoint]; dup || r.Utxo.Value < 0 || r.Utxo.Value > maxSatoshi {
			return fmt.Errorf("required input %d: duplicate or invalid value %d", i, r.Utxo.Value)
		}

		required[r.Utxo.OutPoint] = struct{}{}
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

	for _, r := range p.Required {
		seen[r.Utxo.OutPoint] = struct{}{}
	}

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
