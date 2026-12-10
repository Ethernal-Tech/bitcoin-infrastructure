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
	// SigningHeight is H_b, the head height at signing. cancel_b is final CancelAfterBlocks
	// blocks after it.
	SigningHeight uint32
	// BaseFeeRate is the base fee rate in sat/kvB, between 1 and MaxBaseFeeRate. The batch pays
	// BatchFeeMultiplierPct percent of it and the cancel CancelFeeMultiplierPct percent.
	BaseFeeRate int64
	// IncrementalRelayFee is the incremental relay fee in sat/kvB that the cancel must add on
	// top of the batch fee to replace it. DefaultIncrementalRelayFee when zero.
	IncrementalRelayFee int64
	// BatchFeeMultiplierPct is DefaultBatchFeeMultiplierPct (120) when zero.
	BatchFeeMultiplierPct int64
	// CancelFeeMultiplierPct is DefaultCancelFeeMultiplierPct (175) when zero.
	CancelFeeMultiplierPct int64
	// CancelAfterBlocks is DefaultCancelAfterBlocks (6) when zero.
	CancelAfterBlocks uint32
	// MaxFeeUtxoCount is the most fee inputs a batch may have; 1 when zero. More than one is
	// used only when the first cannot pay the batch and its cancel.
	MaxFeeUtxoCount int
	// MinBridgingInputs asks the coin selection to pad the batch with further bridging UTXOs
	// up to this many inputs (consolidation), as far as the input limit allows. 0 for none.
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
	// in any order. Confirmed is not checked: the caller passes the confirmed view.
	BridgingUtxos []provider.Utxo
	FeeUtxos      []provider.Utxo

	// Bridge and Fee are the scripts of the two addresses.
	Bridge *wallet.MultiATaprootScript
	Fee    *wallet.MultiATaprootScript
}

// config is BatchParams with its defaults filled in.
type config struct {
	BatchParams
	batchWU, feeWU int // weight of one bridging and one fee input
}

func (p BatchParams) normalize() (*config, error) {
	c := &config{BatchParams: p}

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
	case c.IncrementalRelayFee < 0 || c.IncrementalRelayFee > MaxBaseFeeRate:
		return nil, fmt.Errorf("%w: incremental relay fee %d sat/kvB", ErrInvalidParams, c.IncrementalRelayFee)
	case c.BatchFeeMultiplierPct < pctDivisor || c.BatchFeeMultiplierPct > maxMultiplierPct:
		return nil, fmt.Errorf("%w: batch fee multiplier %d%%", ErrInvalidParams, c.BatchFeeMultiplierPct)
	case c.CancelFeeMultiplierPct < pctDivisor || c.CancelFeeMultiplierPct > maxMultiplierPct:
		return nil, fmt.Errorf("%w: cancel fee multiplier %d%%", ErrInvalidParams, c.CancelFeeMultiplierPct)
	case c.MaxFeeUtxoCount < 1 || c.MaxFeeUtxoCount > wallet.MaxWitnessSignatures/2:
		return nil, fmt.Errorf("%w: at most %d fee inputs are supported, got %d",
			ErrInvalidParams, wallet.MaxWitnessSignatures/2, c.MaxFeeUtxoCount)
	case c.MinBridgingInputs < 0:
		return nil, fmt.Errorf("%w: negative minimum of bridging inputs", ErrInvalidParams)
	case len(c.Receivers) == 0:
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
// fractional. The builder applies the same bound to the real outputs.
func MaxInputsPerBatch(outputs int, script *wallet.MultiATaprootScript) int {
	return maxInputs(outputs*p2trOutputVSize, 0, InputWeight(script))
}

// maxInputs is the same bound for outputs of a known total size outputVSize and with usedWU
// weight units already taken by other inputs, every input here weighing inputWU.
func maxInputs(outputVSize, usedWU, inputWU int) int {
	budgetWU := (maxPayoutVSize-payoutOverheadVSize-outputVSize-anchorVSize-tagVSize)*weightPerByte - usedWU

	return max(budgetWU/inputWU, 0)
}

// BuildBatch builds the payout batch b and its pre-signed cancel_b as one wallet.Batch, the
// record every validator signs. The same parameters give the same bytes on every machine.
//
// Inputs are the bridging UTXOs chosen by the Cardano-style coin selection, then the fee UTXOs,
// each group sorted by outpoint. Outputs, in order: the receivers aggregated per script and
// sorted by (script, amount); the bridging change when it reaches dust (a smaller remainder
// goes to the fee change); one fee change; the P2A anchor of AnchorValue; the SKYB tag. The
// bridging side pays exactly the receivers and the fee receivers, so the network fee comes only
// from the fee inputs. The fee is ceil(vsize x base rate x multiplier) with the exact vsize of
// the signed transaction.
//
// Fee inputs are added one at a time (up to MaxFeeUtxoCount, largest first) until the fee pool
// pays b and cancel_b; if they never do, the error wraps ErrFeePoolInsufficient. Other errors
// wrap ErrNonStandardScript, ErrDustOutput, ErrInsufficientFunds, ErrTooManyInputs,
// ErrDuplicateUtxo or ErrInvalidParams.
func BuildBatch(p BatchParams) (*wallet.Batch, error) {
	cfg, err := p.normalize()
	if err != nil {
		return nil, err
	}

	receivers, err := aggregateReceivers(p.Receivers)
	if err != nil {
		return nil, err
	}

	var feeReceivers int64

	for _, amount := range p.FeeReceivers {
		if amount < 0 {
			return nil, fmt.Errorf("%w: negative fee receiver amount", ErrInvalidParams)
		}

		if feeReceivers, err = addAmounts(feeReceivers, amount); err != nil {
			return nil, err
		}
	}

	bridging, reserved, fees, err := prepareUtxos(p)
	if err != nil {
		return nil, err
	}

	var receiversOut int64

	outputVSize := 2 * p2trOutputVSize // bridging change and fee change

	for _, r := range receivers {
		if receiversOut, err = addAmounts(receiversOut, r.Amount); err != nil {
			return nil, err
		}

		outputVSize += OutputVSize(r.PkScript)
	}

	need, err := addAmounts(receiversOut, feeReceivers)
	if err != nil {
		return nil, err
	}

	// An input is worth spending only when it adds less in fees than it holds.
	minValue := ceilDiv(int64(cfg.batchWU)*cfg.BaseFeeRate*cfg.BatchFeeMultiplierPct,
		weightPerByte*vbytesPerKvB*pctDivisor)

	var poolErr error

	for nFee := 1; nFee <= cfg.MaxFeeUtxoCount && nFee <= len(fees); nFee++ {
		// the fee inputs take their share of the TRUC budget before the bridging inputs
		limit := min(maxInputs(outputVSize, nFee*cfg.feeWU, cfg.batchWU), wallet.MaxWitnessSignatures)

		selected, err := selectBridging(bridging, reserved, need, limit, cfg.MinBridgingInputs, minValue)
		if err != nil {
			if poolErr != nil {
				return nil, poolErr
			}

			return nil, err
		}

		batch, err := cfg.assemble(receivers, selected, fees[:nFee], feeReceivers)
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

// aggregateReceivers merges the receivers per script and sorts them by (script, amount),
// without map iteration. Every merged output must be a standard output above dust.
func aggregateReceivers(in []Receiver) ([]Receiver, error) {
	sorted := make([]Receiver, 0, len(in))

	for i, r := range in {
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
		if err := ValidateOutput(r.PkScript, r.Amount); err != nil {
			return nil, fmt.Errorf("receiver %x: %w", r.PkScript, err)
		}
	}

	return out, nil
}

// prepareUtxos validates and sorts the three UTXO lists and refuses an outpoint that appears
// twice anywhere. The fee list comes back largest value first (outpoint breaks ties), so that
// the fewest fee inputs pay the batch; the others by outpoint.
func prepareUtxos(p BatchParams) (bridging, reserved, fees []provider.Utxo, err error) {
	bridging = slices.Clone(p.BridgingUtxos)
	reserved = slices.Clone(p.ReservedBridgingInputs)
	fees = slices.Clone(p.FeeUtxos)

	all := make([]wire.OutPoint, 0, len(bridging)+len(reserved)+len(fees))

	for _, list := range [][]provider.Utxo{bridging, reserved, fees} {
		for _, u := range list {
			if u.Value < 1 || u.Value > maxSatoshi {
				return nil, nil, nil, fmt.Errorf("%w: UTXO %s has value %d", ErrInvalidParams, u.OutPoint, u.Value)
			}

			all = append(all, u.OutPoint)
		}
	}

	slices.SortFunc(all, compareOutPoints)

	for i := 1; i < len(all); i++ {
		if all[i] == all[i-1] {
			return nil, nil, nil, fmt.Errorf("%w: %s", ErrDuplicateUtxo, all[i])
		}
	}

	byOutPoint := func(a, b provider.Utxo) int { return compareOutPoints(a.OutPoint, b.OutPoint) }

	slices.SortFunc(bridging, byOutPoint)
	slices.SortFunc(reserved, byOutPoint)
	slices.SortFunc(fees, func(a, b provider.Utxo) int {
		if c := cmp.Compare(b.Value, a.Value); c != 0 {
			return c
		}

		return byOutPoint(a, b)
	})

	return bridging, reserved, fees, nil
}

// assemble builds b and cancel_b for one choice of inputs.
//
// Two passes, as the Cardano batcher does: a draft with a fee of zero is measured with the
// batch's own signed-size computation, the fee follows from that size, the fee change is set,
// and the result is measured again; the larger fee wins.
func (c *config) assemble(
	receivers []Receiver, bridgingIns, feeIns []provider.Utxo, feeReceivers int64,
) (*wallet.Batch, error) {
	var bridgingIn, feeIn, receiversOut int64

	for _, u := range bridgingIns {
		bridgingIn += u.Value
	}

	for _, u := range feeIns {
		feeIn += u.Value
	}

	for _, r := range receivers {
		receiversOut += r.Amount
	}

	bridgingChange := bridgingIn - receiversOut - feeReceivers
	if bridgingChange < 0 {
		return nil, fmt.Errorf("%w: the bridging inputs hold %d sat, the batch pays %d sat",
			ErrInsufficientFunds, bridgingIn, receiversOut+feeReceivers)
	}

	// A bridging remainder that is dust would be an unrelayable output: it goes to the fee change.
	bridgeDust := DustThreshold(c.Bridge.PkScript())

	var dustToFee int64

	if bridgingChange < bridgeDust {
		dustToFee, bridgingChange = bridgingChange, 0
	}

	pool := feeIn + feeReceivers + dustToFee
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

	if bridgingChange > 0 {
		batch.Tx.AddTxOut(wire.NewTxOut(bridgingChange, c.Bridge.PkScript()))
	}

	feeChangeIndex := len(batch.Tx.TxOut)

	batch.Tx.AddTxOut(wire.NewTxOut(pool-AnchorValue, c.Fee.PkScript()))
	batch.Tx.AddTxOut(wire.NewTxOut(AnchorValue, AnchorScript()))
	batch.Tx.AddTxOut(wire.NewTxOut(0, BatchTagScript(c.BatchID)))

	feeAt := func(vsize int) int64 { return feeCeil(vsize, c.BaseFeeRate, c.BatchFeeMultiplierPct) }

	setFee := func(fee int64) error {
		if pool-AnchorValue-fee < feeDust {
			return fmt.Errorf("%w: a fee of %d sat leaves %d sat of the fee pool, the anchor of %d sat"+
				" and a fee change of at least %d sat do not fit",
				ErrFeePoolInsufficient, fee, pool, AnchorValue, feeDust)
		}

		batch.Tx.TxOut[feeChangeIndex].Value = pool - AnchorValue - fee

		return nil
	}

	// pass 1: the draft pays no fee; its size sets the first fee
	vsize, _, err := batch.SignedVSize()
	if err != nil {
		return nil, fmt.Errorf("measure batch: %w", err)
	}

	fee := feeAt(vsize)
	if err := setFee(fee); err != nil {
		return nil, err
	}

	// pass 2: measured again with the fee change in place; the larger fee wins
	if vsize, _, err = batch.SignedVSize(); err != nil {
		return nil, fmt.Errorf("measure batch: %w", err)
	}

	if err := setFee(max(fee, feeAt(vsize))); err != nil {
		return nil, err
	}

	cancel, err := BuildCancel(batch, CancelParams{
		BatchID:                c.BatchID,
		SigningHeight:          c.SigningHeight,
		CancelAfterBlocks:      c.CancelAfterBlocks,
		BaseFeeRate:            c.BaseFeeRate,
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

	return batch, nil
}

func sortedByOutPoint(in []provider.Utxo) []provider.Utxo {
	out := slices.Clone(in)
	slices.SortFunc(out, func(a, b provider.Utxo) int { return compareOutPoints(a.OutPoint, b.OutPoint) })

	return out
}
