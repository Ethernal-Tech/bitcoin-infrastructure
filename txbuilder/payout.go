package txbuilder

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"slices"

	"github.com/btcsuite/btcd/wire/v2"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
)

const (
	// BatchSequence is the nSequence of every input of a batch and of its cancel: it signals
	// replaceability and, being below 0xffffffff, makes nLockTime count.
	BatchSequence = 0xfffffffd

	// maxLockTime is the largest value nLockTime still reads as a block height.
	maxLockTime = 499_999_999

	// maxPayoutVSize is the TRUC limit on the virtual size of a transaction.
	maxPayoutVSize = 10_000
	// payoutOverheadVSize is the fixed part of a transaction the input cap budgets: version,
	// locktime, counts and the segwit marker, rounded up from 10.5 vB.
	payoutOverheadVSize = 11
	// p2trOutputVSize is the size of a P2TR output: value, length and the 34-byte script.
	p2trOutputVSize = 43
	// inputBaseWeight is the non-witness part of an input (outpoint, empty scriptSig, sequence)
	// in weight units.
	inputBaseWeight = (32 + 4 + 1 + 4) * weightPerByte
)

// Receiver is a payout: an amount in satoshis to a scriptPubKey.
type Receiver struct {
	PkScript []byte
	Amount   int64
}

// BatchParams are the inputs of BuildBatch. All validators must pass the same values.
type BatchParams struct {
	// BatchID is the identity written into the SKYB tag of the batch and the SKYC tag of its
	// cancel.
	BatchID uint64
	// Height is the reference height H, written into nLockTime of the batch.
	Height uint32
	// SigningHeight is H_b, the head height at signing, and at least Height (cancel_b must
	// never be final before b). nLockTime of cancel_b is SigningHeight + CancelAfterBlocks: it
	// enters the mempool once the tip has reached that height and can be mined in the next block
	// at the earliest, H_b + 7 with the default.
	SigningHeight uint32
	// BaseFeeRate is the base fee rate in sat/kvB, between 1 and MaxBaseFeeRate. The caller has
	// already clamped it to its configured minimum and maximum rate; the builder only refuses
	// values outside 1..MaxBaseFeeRate. The batch pays BatchFeeMultiplierPct percent of it and
	// the cancel CancelFeeMultiplierPct percent, never less than MinRelayFee.
	BaseFeeRate int64
	// MinRelayFee is the lowest rate in sat/kvB any transaction of the pair pays. A zero value
	// means DefaultMinRelayFee (1000).
	MinRelayFee int64
	// IncrementalRelayFee is the incremental relay fee in sat/kvB that the cancel must add on
	// top of the batch fee to replace it. A zero value means DefaultIncrementalRelayFee.
	IncrementalRelayFee int64
	// BatchFeeMultiplierPct is DefaultBatchFeeMultiplierPct (120) when zero.
	BatchFeeMultiplierPct int64
	// CancelFeeMultiplierPct is DefaultCancelFeeMultiplierPct (175) when zero.
	CancelFeeMultiplierPct int64
	// CancelAfterBlocks is DefaultCancelAfterBlocks (6) when zero.
	CancelAfterBlocks uint32
	// MaxFeeUtxoCount is the most fee inputs taken from FeeUtxos; 1 when zero. More than one is
	// used only when the first cannot pay the batch and its cancel. RequiredFeeInputs are counted
	// separately: the effective limit on fee inputs is len(RequiredFeeInputs) + MaxFeeUtxoCount,
	// so a top-up can always join a required input even when MaxFeeUtxoCount is 1.
	MaxFeeUtxoCount int
	// RequiredFeeInputs are fee-address UTXOs the batch (and so its cancel) always spends, in
	// every version of it, whatever their value. Spending a common input makes all versions of
	// one batch conflict, so at most one of them can confirm (the batcher passes the fee change
	// of the transaction that settled the previous batch). They are not part of FeeUtxos: an
	// outpoint listed in both is ErrDuplicateUtxo. The builder cannot see the script of a UTXO:
	// that they are fee-address UTXOs is the caller's guarantee, like it is for FeeUtxos. FeeUtxos
	// fill the remaining slots, largest value first, ties by outpoint, only while the fee pool
	// cannot pay the batch and its cancel; the required inputs alone are tried first.
	RequiredFeeInputs []provider.Utxo
	// MinBridgingInputs asks the coin selection to pad the batch with further bridging UTXOs
	// up to this many inputs (consolidation), as far as the input limit allows. 0 for none.
	// Padding is best effort: when it makes the fee pool insufficient the batch is built
	// without it.
	MinBridgingInputs int

	// Receivers are the payouts. They are aggregated per scriptPubKey and sorted.
	Receivers []Receiver
	// FeeReceivers are amounts the bridging side moves to the fee address (the bridging fee of
	// each request, the minimum fee of each refund). They are not outputs of their own: they
	// join the fee change.
	FeeReceivers []int64
	// ReservedBridgingInputs are bridging UTXOs the batch must spend (refunded deposits); they
	// are not part of BridgingUtxos.
	ReservedBridgingInputs []provider.Utxo
	// BridgingUtxos and FeeUtxos are the confirmed UTXOs of the bridging and the fee address,
	// in any order. A UTXO that is not Confirmed is refused (ErrInvalidParams). Order inside a
	// group is by outpoint: the transaction id as displayed (hex of the reversed hash), then
	// the index; anything that must reproduce the batch (the oracle) has to use that order.
	BridgingUtxos []provider.Utxo
	FeeUtxos      []provider.Utxo

	// Runes, when set, is the bridged rune: who gets it, and which of the UTXOs above carry it.
	Runes *RunesParams

	// Bridge and Fee are the scripts of the two addresses.
	Bridge *wallet.MultiATaprootScript
	Fee    *wallet.MultiATaprootScript
}

// config is BatchParams with its defaults filled in.
type config struct {
	BatchParams
	batchWU, feeWU int // weight of one bridging and one fee input
}

func (p BatchParams) normalize(needReceivers bool) (*config, error) {
	c := &config{BatchParams: p}

	c.MinRelayFee = cmp.Or(c.MinRelayFee, DefaultMinRelayFee)
	c.IncrementalRelayFee = cmp.Or(c.IncrementalRelayFee, DefaultIncrementalRelayFee)
	c.BatchFeeMultiplierPct = cmp.Or(c.BatchFeeMultiplierPct, DefaultBatchFeeMultiplierPct)
	c.CancelFeeMultiplierPct = cmp.Or(c.CancelFeeMultiplierPct, DefaultCancelFeeMultiplierPct)
	c.CancelAfterBlocks = cmp.Or(c.CancelAfterBlocks, DefaultCancelAfterBlocks)
	c.MaxFeeUtxoCount = cmp.Or(c.MaxFeeUtxoCount, 1)

	switch {
	case c.Bridge == nil || c.Fee == nil:
		return nil, fmt.Errorf("%w: the bridging and the fee script are required", ErrInvalidParams)
	case c.BaseFeeRate < 1 || c.BaseFeeRate > MaxBaseFeeRate:
		return nil, fmt.Errorf("%w: base fee rate %d sat/kvB is outside 1..%d",
			ErrInvalidParams, c.BaseFeeRate, MaxBaseFeeRate)
	case c.MinRelayFee < 0 || c.MinRelayFee > MaxBaseFeeRate:
		return nil, fmt.Errorf("%w: minimum relay fee %d sat/kvB", ErrInvalidParams, c.MinRelayFee)
	case c.Height > c.SigningHeight:
		return nil, fmt.Errorf("%w: reference height %d is above the signing height %d: cancel_b would be final"+
			" before b", ErrInvalidParams, c.Height, c.SigningHeight)
	case c.IncrementalRelayFee < 0 || c.IncrementalRelayFee > MaxBaseFeeRate:
		return nil, fmt.Errorf("%w: incremental relay fee %d sat/kvB", ErrInvalidParams, c.IncrementalRelayFee)
	case c.BatchFeeMultiplierPct < pctDivisor || c.BatchFeeMultiplierPct > maxMultiplierPct:
		return nil, fmt.Errorf("%w: batch fee multiplier %d%%", ErrInvalidParams, c.BatchFeeMultiplierPct)
	case c.CancelFeeMultiplierPct < pctDivisor || c.CancelFeeMultiplierPct > maxMultiplierPct:
		return nil, fmt.Errorf("%w: cancel fee multiplier %d%%", ErrInvalidParams, c.CancelFeeMultiplierPct)
	case c.MaxFeeUtxoCount < 1 || c.MaxFeeUtxoCount > wallet.MaxWitnessSignatures/2:
		return nil, fmt.Errorf("%w: at most %d fee inputs are supported, got %d",
			ErrInvalidParams, wallet.MaxWitnessSignatures/2, c.MaxFeeUtxoCount)
	case len(c.RequiredFeeInputs)+c.MaxFeeUtxoCount > wallet.MaxWitnessSignatures/2:
		return nil, fmt.Errorf("%w: %d required and up to %d further fee inputs exceed the %d the witness allows",
			ErrInvalidParams, len(c.RequiredFeeInputs), c.MaxFeeUtxoCount, wallet.MaxWitnessSignatures/2)
	case c.MinBridgingInputs < 0:
		return nil, fmt.Errorf("%w: negative minimum of bridging inputs", ErrInvalidParams)
	case needReceivers && len(c.Receivers) == 0 && (c.Runes == nil || len(c.Runes.Receivers) == 0):
		return nil, fmt.Errorf("%w: no receivers", ErrInvalidParams)
	case uint64(c.Height) > maxLockTime || uint64(c.SigningHeight)+uint64(c.CancelAfterBlocks) > maxLockTime:
		return nil, fmt.Errorf("%w: heights %d and %d+%d are not block heights",
			ErrInvalidParams, c.Height, c.SigningHeight, c.CancelAfterBlocks)
	}

	c.batchWU = InputWeight(c.Bridge)
	c.feeWU = InputWeight(c.Fee)

	return c, nil
}

// InputWeight is the exact weight in weight units of an input spending the script with a full
// witness (k signatures): the outpoint, an empty scriptSig and the sequence at 4 WU per byte,
// plus the witness bytes at 1 WU each. A virtual size is the weight divided by 4.
func InputWeight(script *wallet.MultiATaprootScript) int {
	return inputBaseWeight + script.WitnessSize()
}

// MaxInputsPerBatch returns how many inputs spending the script fit one TRUC batch (10,000 vB)
// with the given number of P2TR outputs, the anchor and the batch tag:
//
//	floor((10000 - 11 - 43 x outputs - anchorVB) / perInputVB)
//
// where anchorVB is the anchor plus the tag (36) and perInputVB is InputWeight / 4, kept
// fractional. outputs counts every output, so a count of 253 or more adds the larger varint
// (the figure is guidance and BuildBatch, which applies the same bound to the real outputs,
// is the authority).
func MaxInputsPerBatch(outputs int, script *wallet.MultiATaprootScript) int {
	return maxInputs(outputs*p2trOutputVSize, outputs, 0, InputWeight(script))
}

// maxInputs is the same bound for outputs of a known total size outputVSize and count outputs
// (the output count varint is larger from 253 outputs on), and with usedWU weight units already
// taken by other inputs, every input here weighing inputWU.
func maxInputs(outputVSize, outputs, usedWU, inputWU int) int {
	countExtra := wire.VarIntSerializeSize(uint64(max(outputs, 0))) - 1
	overhead := payoutOverheadVSize + countExtra + outputVSize + anchorVSize + tagVSize
	budgetWU := (maxPayoutVSize-overhead)*weightPerByte - usedWU

	return max(budgetWU/inputWU, 0)
}

// ReceiverOutputBudget returns the virtual bytes a batch has left for its receiver outputs: the
// TRUC limit of 10,000 vB less the fixed part, the two change outputs, the anchor, the tag, and
// one bridging and one fee input. Sum OutputVSize of the aggregated receivers and compare; for
// P2TR receivers (43 vB) the cap is the budget divided by 43. The batcher splits the receivers
// over several batches when they do not fit, which BuildBatch reports as ErrTooManyOutputs.
// The figure assumes at most 252 outputs, as the count then takes one byte. It is approximate
// guidance for the batcher's planning; BuildBatch is the authority and may refuse a set that
// this figure admits (or the other way round) by a few bytes.
func ReceiverOutputBudget(bridge, fee *wallet.MultiATaprootScript) int {
	return receiverBudget(InputWeight(bridge), InputWeight(fee), 1, 1)
}

// receiverBudget is ReceiverOutputBudget for a batch with the given number of outputs in all and of
// fee inputs.
func receiverBudget(bridgeWU, feeWU, outputs, feeInputs int) int {
	countExtra := wire.VarIntSerializeSize(uint64(outputs)) - 1 //nolint:gosec // outputs is not negative
	fixed := payoutOverheadVSize + countExtra + 2*p2trOutputVSize + anchorVSize + tagVSize
	budgetWU := (maxPayoutVSize-fixed)*weightPerByte - bridgeWU - feeInputs*feeWU

	return max(budgetWU/weightPerByte, 0)
}

// BuildBatch builds the payout batch b and its pre-signed cancel_b as one wallet.Batch, the
// record every validator signs. The same parameters give the same bytes on every machine.
//
// Inputs are the bridging UTXOs chosen by the Cardano-style coin selection, then the fee UTXOs,
// each group sorted by outpoint. Outputs, in order: the receivers aggregated per script and
// sorted by (script, amount); the bridging change when there is one; one fee change; the P2A
// anchor of AnchorValue; the SKYB tag. The bridging side pays exactly the receivers and the fee
// receivers, so the network fee comes only from the fee inputs: when the selection would leave
// a remainder between 0 and the dust limit, it is repeated for a larger amount so that the
// change reaches dust (ErrBridgingChangeDust when no such selection exists). The fee is
// ceil(vsize x base rate x multiplier) with the exact vsize of the signed transaction, and at
// least MinRelayFee.
//
// The required fee inputs (RequiredFeeInputs) are always spent; further fee inputs are added one
// at a time (up to MaxFeeUtxoCount, largest first) until the fee pool pays b and cancel_b; if they
// never do, the error wraps ErrFeePoolInsufficient. Other errors
// wrap ErrNonStandardScript, ErrDustOutput, ErrInsufficientFunds, ErrTooManyInputs,
// ErrTooManyOutputs, ErrBridgingChangeDust, ErrDuplicateUtxo, ErrInsufficientRunes or ErrInvalidParams.
// With Runes set, the rune receivers follow the receivers, each with RunePostage satoshis. When an
// input carries the rune, the batch also has a bridging output for the rest of the runes, before the
// bridging change (it takes a remainder below the dust limit, so ErrBridgingChangeDust does not occur),
// and the runestone, before the tag. The result has passed CheckRuneAllocation.
//
// ErrBridgingChangeDust is not transient: retrying the same request set gives the same error.
// The batcher must change the set (defer or split requests) or wait for new bridging UTXOs.
func BuildBatch(p BatchParams) (*wallet.Batch, error) {
	cfg, err := p.normalize(true)
	if err != nil {
		return nil, err
	}

	batch, err := cfg.build()
	if err != nil && cfg.MinBridgingInputs > 0 && errors.Is(err, ErrFeePoolInsufficient) {
		// consolidation padding is best effort: it must not be what stops a payout
		cfg.MinBridgingInputs = 0

		return cfg.build()
	}

	return batch, err
}

func (cfg *config) build() (*wallet.Batch, error) {
	receivers, err := cfg.aggregateReceivers()
	if err != nil {
		return nil, err
	}

	var feeReceivers int64

	for _, amount := range cfg.FeeReceivers {
		if amount < 0 {
			return nil, fmt.Errorf("%w: negative fee receiver amount", ErrInvalidParams)
		}

		if feeReceivers, err = addAmounts(feeReceivers, amount); err != nil {
			return nil, err
		}
	}

	bridging, reserved, required, fees, err := prepareUtxos(cfg.BatchParams)
	if err != nil {
		return nil, err
	}

	runeReceivers, err := cfg.Runes.aggregate(cfg.Bridge.PkScript(), cfg.Fee.PkScript())
	if err != nil {
		return nil, err
	}

	// UTXOs with the rune are only spent for the rune receivers; those chosen count as reserved
	bridging, bearing := cfg.Runes.split(bridging)

	runeInputs, err := cfg.Runes.selectInputs(bearing, reserved, runeReceivers)
	if err != nil {
		return nil, err
	}

	reserved = append(reserved, runeInputs...)
	firstRune := len(receivers)

	for _, r := range runeReceivers {
		receivers = append(receivers, Receiver{PkScript: r.PkScript, Amount: RunePostage})
	}

	var receiversOut int64

	receiversVSize := 0

	for _, r := range receivers {
		if receiversOut, err = addAmounts(receiversOut, r.Amount); err != nil {
			return nil, err
		}

		receiversVSize += OutputVSize(r.PkScript)
	}

	runeOuts, err := cfg.runeOutputs(firstRune, runeReceivers, reserved, required)
	if err != nil {
		return nil, err
	}

	runeCount, runeVSize, _ := runeOuts.size()
	fixedVSize := receiversVSize + runeVSize

	// receivers, two changes, the anchor and the tag
	minFeeInputs := max(len(cfg.RequiredFeeInputs), 1)
	if budget := receiverBudget(cfg.batchWU, cfg.feeWU, len(receivers)+4+runeCount, minFeeInputs); fixedVSize > budget {
		return nil, fmt.Errorf("%w: %d receiver outputs take %d vB, at most %d vB fit one batch",
			ErrTooManyOutputs, len(receivers), fixedVSize, budget)
	}

	payments, err := addAmounts(receiversOut, feeReceivers)
	if err != nil {
		return nil, err
	}

	// An input is worth spending only when it adds less in fees than it holds.
	minValue := ceilDiv(int64(cfg.batchWU)*cfg.BaseFeeRate*cfg.BatchFeeMultiplierPct,
		weightPerByte*vbytesPerKvB*pctDivisor)
	bridgeDust := DustThreshold(cfg.Bridge.PkScript())

	var poolErr error

	// with required inputs those alone are tried first; without, at least one fee input is needed
	for extra := 0; extra <= cfg.MaxFeeUtxoCount && extra <= len(fees); extra++ {
		if len(required) == 0 && extra == 0 {
			continue
		}

		nFee := len(required) + extra
		feeIns := append(slices.Clone(required), fees[:extra]...)

		// a fee input can carry the rune too, by mistake of a sender
		runeOuts, err := cfg.runeOutputs(firstRune, runeReceivers, reserved, feeIns)
		if err != nil {
			return nil, err
		}

		runeCount, runeVSize, postage := runeOuts.size()
		fixedVSize := receiversVSize + runeVSize
		outputs := len(receivers) + 4 + runeCount

		need, err := addAmounts(payments, postage)
		if err != nil {
			return nil, err
		}

		// the fee inputs take their share of the receivers' budget: with more of them fewer receivers fit
		if budget := receiverBudget(cfg.batchWU, cfg.feeWU, outputs, nFee); fixedVSize > budget {
			return nil, fmt.Errorf("%w: %d receiver outputs take %d vB, at most %d vB fit one batch with %d fee inputs",
				ErrTooManyOutputs, len(receivers), fixedVSize, budget, nFee)
		}

		// the fee inputs take their share of the TRUC budget before the bridging inputs
		limit := min(maxInputs(2*p2trOutputVSize+fixedVSize, outputs, nFee*cfg.feeWU, cfg.batchWU),
			wallet.MaxWitnessSignatures)

		selected, err := selectBridging(bridging, reserved, need, limit, cfg.MinBridgingInputs, minValue)
		if err == nil && runeOuts == nil { // with runes, the output for them takes such a remainder
			// the bridging address loses exactly the receivers and the fee receivers: a remainder
			// below dust is no output and no fee, so more is selected until the change is dust
			if remainder := sumValues(selected) - need; remainder > 0 && remainder < bridgeDust {
				selected, err = selectBridging(bridging, reserved, need+bridgeDust, limit, cfg.MinBridgingInputs, minValue)
				if err != nil {
					err = fmt.Errorf("%w: %d sat would be left over, below the dust limit of %d sat: %w",
						ErrBridgingChangeDust, remainder, bridgeDust, err)
				}
			}
		}

		if err != nil {
			if poolErr != nil {
				return nil, poolErr
			}

			return nil, err
		}

		batch, err := cfg.assemble(receivers, selected, feeIns, feeReceivers, runeOuts)
		if err == nil {
			return batch, nil
		}

		if !errors.Is(err, ErrFeePoolInsufficient) {
			return nil, err
		}

		poolErr = err
	}

	if poolErr == nil {
		poolErr = fmt.Errorf("%w: the fee address has no UTXO", ErrFeePoolInsufficient)
	}

	return nil, poolErr
}

func sumValues(utxos []provider.Utxo) int64 {
	var sum int64

	for _, u := range utxos {
		sum += u.Value
	}

	return sum
}

// aggregateReceivers merges the receivers per script and sorts them by (script, amount),
// without map iteration. Every merged output must be a standard output above dust and none may
// pay to the bridging or the fee address itself.
func (cfg *config) aggregateReceivers() ([]Receiver, error) {
	sorted := make([]Receiver, 0, len(cfg.Receivers))

	for i, r := range cfg.Receivers {
		if len(r.PkScript) == 0 {
			return nil, fmt.Errorf("%w: receiver %d has no script", ErrInvalidParams, i)
		}

		if r.Amount < 1 || r.Amount > maxSatoshi {
			return nil, fmt.Errorf("%w: receiver %d has amount %d", ErrInvalidParams, i, r.Amount)
		}

		sorted = append(sorted, Receiver{PkScript: bytes.Clone(r.PkScript), Amount: r.Amount})
	}

	slices.SortFunc(sorted, func(a, b Receiver) int {
		if c := bytes.Compare(a.PkScript, b.PkScript); c != 0 {
			return c
		}

		return cmp.Compare(a.Amount, b.Amount)
	})

	out := make([]Receiver, 0, len(sorted))

	for _, r := range sorted {
		if last := len(out) - 1; last >= 0 && bytes.Equal(out[last].PkScript, r.PkScript) {
			sum, err := addAmounts(out[last].Amount, r.Amount)
			if err != nil {
				return nil, err
			}

			out[last].Amount = sum

			continue
		}

		out = append(out, r)
	}

	for _, r := range out {
		if bytes.Equal(r.PkScript, cfg.Bridge.PkScript()) || bytes.Equal(r.PkScript, cfg.Fee.PkScript()) {
			return nil, fmt.Errorf("%w: receiver %x is the bridging or the fee address", ErrInvalidParams, r.PkScript)
		}

		if err := ValidateOutput(r.PkScript, r.Amount); err != nil {
			return nil, fmt.Errorf("receiver %x: %w", r.PkScript, err)
		}
	}

	return out, nil
}

// prepareUtxos validates and sorts the four UTXO lists and refuses an outpoint that appears
// twice anywhere. The fee list comes back largest value first (outpoint breaks ties), so that
// the fewest fee inputs pay the batch; the others by outpoint.
func prepareUtxos(p BatchParams) (bridging, reserved, required, fees []provider.Utxo, err error) {
	bridging = slices.Clone(p.BridgingUtxos)
	reserved = slices.Clone(p.ReservedBridgingInputs)
	required = slices.Clone(p.RequiredFeeInputs)
	fees = slices.Clone(p.FeeUtxos)

	all := make([]wire.OutPoint, 0, len(bridging)+len(reserved)+len(required)+len(fees))

	for _, list := range [][]provider.Utxo{bridging, reserved, required, fees} {
		for _, u := range list {
			if u.Value < 1 || u.Value > maxSatoshi {
				return nil, nil, nil, nil, fmt.Errorf("%w: UTXO %s has value %d", ErrInvalidParams, u.OutPoint, u.Value)
			}

			if !u.Confirmed {
				return nil, nil, nil, nil, fmt.Errorf("%w: UTXO %s is not confirmed", ErrInvalidParams, u.OutPoint)
			}

			all = append(all, u.OutPoint)
		}
	}

	slices.SortFunc(all, compareOutPoints)

	for i := 1; i < len(all); i++ {
		if all[i] == all[i-1] {
			return nil, nil, nil, nil, fmt.Errorf("%w: %s", ErrDuplicateUtxo, all[i])
		}
	}

	byOutPoint := func(a, b provider.Utxo) int { return compareOutPoints(a.OutPoint, b.OutPoint) }

	slices.SortFunc(bridging, byOutPoint)
	slices.SortFunc(reserved, byOutPoint)
	slices.SortFunc(required, byOutPoint)
	slices.SortFunc(fees, func(a, b provider.Utxo) int {
		if c := cmp.Compare(b.Value, a.Value); c != 0 {
			return c
		}

		return byOutPoint(a, b)
	})

	return bridging, reserved, required, fees, nil
}

// assemble builds b and cancel_b for one choice of inputs.
//
// The signed size of a transaction does not depend on the values of its outputs (they take eight
// bytes whatever they are), so one measurement of a draft whose fee change pays no fee fixes the
// fee, and the fee change is set from it.
func (c *config) assemble(
	receivers []Receiver, bridgingIns, feeIns []provider.Utxo, feeReceivers int64, runeOuts *runeOutputs,
) (*wallet.Batch, error) {
	var receiversOut int64

	for _, r := range receivers {
		receiversOut += r.Amount
	}

	bridgingIn, feeIn := sumValues(bridgingIns), sumValues(feeIns)

	// the selection leaves no remainder below dust, so the change is an output or nothing
	_, _, runeChange := runeOuts.size()
	bridgingChange := bridgingIn - receiversOut - feeReceivers - runeChange
	bridgeDust := DustThreshold(c.Bridge.PkScript())

	if runeOuts != nil && bridgingChange > 0 && bridgingChange < bridgeDust {
		runeChange, bridgingChange = runeChange+bridgingChange, 0
	}

	if bridgingChange < 0 || (bridgingChange > 0 && bridgingChange < bridgeDust) {
		return nil, fmt.Errorf("%w: the bridging inputs hold %d sat, the batch pays %d sat",
			ErrInsufficientFunds, bridgingIn, bridgingIn-bridgingChange)
	}

	pool := feeIn + feeReceivers
	feeDust := DustThreshold(c.Fee.PkScript())

	if pool < AnchorValue+feeDust {
		return nil, fmt.Errorf("%w: %d sat from the fee inputs and fee receivers do not cover the anchor of %d sat"+
			" and a fee change of at least %d sat", ErrFeePoolInsufficient, pool, AnchorValue, feeDust)
	}

	batch := &wallet.Batch{
		Tx:     wire.NewMsgTx(wallet.BatchTxVersion),
		Bridge: c.Bridge,
		Fee:    c.Fee,
	}

	batch.Tx.LockTime = c.Height

	for _, group := range []struct {
		utxos []provider.Utxo
		group wallet.InputGroup
	}{{bridgingIns, wallet.GroupBridging}, {sortedByOutPoint(feeIns), wallet.GroupFee}} {
		for _, u := range group.utxos {
			in := wire.NewTxIn(&u.OutPoint, nil, nil)
			in.Sequence = BatchSequence

			batch.Tx.AddTxIn(in)
			batch.Amounts = append(batch.Amounts, u.Value)
			batch.Groups = append(batch.Groups, group.group)
		}
	}

	for _, r := range receivers {
		batch.Tx.AddTxOut(wire.NewTxOut(r.Amount, r.PkScript))
	}

	if runeOuts != nil {
		batch.Tx.AddTxOut(wire.NewTxOut(runeChange, c.Bridge.PkScript()))
	}

	if bridgingChange > 0 {
		batch.Tx.AddTxOut(wire.NewTxOut(bridgingChange, c.Bridge.PkScript()))
	}

	feeChangeIndex := len(batch.Tx.TxOut)

	batch.Tx.AddTxOut(wire.NewTxOut(pool-AnchorValue, c.Fee.PkScript()))
	batch.Tx.AddTxOut(wire.NewTxOut(AnchorValue, AnchorScript()))

	if runeOuts != nil {
		batch.Tx.AddTxOut(wire.NewTxOut(0, runeOuts.runestone))
	}

	batch.Tx.AddTxOut(wire.NewTxOut(0, BatchTagScript(c.BatchID)))
	batch.Runes = c.Runes.atInputs(batch.Tx)

	// the draft pays no fee: the fee change is the whole pool less the anchor
	vsize, _, err := batch.SignedVSize()
	if err != nil {
		return nil, fmt.Errorf("measure batch: %w", err)
	}

	fee := max(feeCeil(vsize, c.BaseFeeRate, c.BatchFeeMultiplierPct), feeAtRate(vsize, c.MinRelayFee))

	if pool-AnchorValue-fee < feeDust {
		return nil, fmt.Errorf("%w: a fee of %d sat leaves %d sat of the fee pool, the anchor of %d sat"+
			" and a fee change of at least %d sat do not fit",
			ErrFeePoolInsufficient, fee, pool, AnchorValue, feeDust)
	}

	batch.Tx.TxOut[feeChangeIndex].Value = pool - AnchorValue - fee

	cancel, err := BuildCancel(batch, CancelParams{
		BatchID:                c.BatchID,
		SigningHeight:          c.SigningHeight,
		CancelAfterBlocks:      c.CancelAfterBlocks,
		BaseFeeRate:            c.BaseFeeRate,
		MinRelayFee:            c.MinRelayFee,
		CancelFeeMultiplierPct: c.CancelFeeMultiplierPct,
		IncrementalRelayFee:    c.IncrementalRelayFee,
	})
	if err != nil {
		return nil, err
	}

	batch.Cancel = cancel

	if err := batch.Validate(); err != nil {
		return nil, fmt.Errorf("validate batch: %w", err)
	}

	if c.Runes != nil {
		if err := CheckRuneAllocation(batch, c.Runes); err != nil {
			return nil, err
		}
	}

	return batch, nil
}

func sortedByOutPoint(in []provider.Utxo) []provider.Utxo {
	out := slices.Clone(in)
	slices.SortFunc(out, func(a, b provider.Utxo) int { return compareOutPoints(a.OutPoint, b.OutPoint) })

	return out
}
