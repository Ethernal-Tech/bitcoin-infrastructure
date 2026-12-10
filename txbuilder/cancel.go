package txbuilder

import (
	"cmp"
	"fmt"

	"github.com/btcsuite/btcd/wire/v2"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
)

// CancelParams are the inputs of BuildCancel.
type CancelParams struct {
	// BatchID goes into the SKYC tag.
	BatchID uint64
	// SigningHeight is H_b, the head height at signing. nLockTime is SigningHeight +
	// CancelAfterBlocks: cancel_b enters the mempool once the tip has reached it and is mined
	// in the next block at the earliest.
	SigningHeight uint32
	// CancelAfterBlocks is DefaultCancelAfterBlocks (6) when zero.
	CancelAfterBlocks uint32
	// BaseFeeRate is the base fee rate in sat/kvB, 1 to MaxBaseFeeRate. The caller has already
	// clamped it to its configured rates; the builder does not.
	BaseFeeRate int64
	// MinRelayFee is the lowest rate in sat/kvB cancel_b pays; DefaultMinRelayFee when zero.
	MinRelayFee int64
	// CancelFeeMultiplierPct is DefaultCancelFeeMultiplierPct (175) when zero.
	CancelFeeMultiplierPct int64
	// IncrementalRelayFee is the incremental relay fee in sat/kvB; DefaultIncrementalRelayFee
	// when zero.
	IncrementalRelayFee int64
}

// BuildCancel builds cancel_b for the batch b: it spends exactly b's fee inputs, in b's order,
// back to the fee address, so it conflicts with b and, once mined, makes b permanently invalid.
// It is version 3, final only from block SigningHeight + CancelAfterBlocks (nLockTime, with an
// nSequence that enforces it) and has the outputs: fee change, the P2A anchor, the SKYC tag.
//
// The fee is max(ceil(multiplier x base rate x vsize), ceil(min relay fee x vsize), fee(b) +
// ceil(incremental x vsize)), the last term being what Bitcoin Core requires of a replacement of
// b (BIP125 rules 3 and 4). The lock time must exceed the one of b, and a batch that does not
// pass Validate is refused (both ErrInvalidParams).
// fee(b) is read from b itself. The error wraps ErrFeePoolInsufficient when b's fee inputs
// cannot pay it, the anchor and a fee change at or above dust.
func BuildCancel(b *wallet.Batch, p CancelParams) (*wire.MsgTx, error) {
	p.MinRelayFee = cmp.Or(p.MinRelayFee, DefaultMinRelayFee)
	p.CancelAfterBlocks = cmp.Or(p.CancelAfterBlocks, DefaultCancelAfterBlocks)
	p.CancelFeeMultiplierPct = cmp.Or(p.CancelFeeMultiplierPct, DefaultCancelFeeMultiplierPct)
	p.IncrementalRelayFee = cmp.Or(p.IncrementalRelayFee, DefaultIncrementalRelayFee)

	switch {
	case b == nil || b.Tx == nil || b.Fee == nil:
		return nil, fmt.Errorf("%w: no batch", ErrInvalidParams)
	case p.BaseFeeRate < 1 || p.BaseFeeRate > MaxBaseFeeRate:
		return nil, fmt.Errorf("%w: base fee rate %d sat/kvB is outside 1..%d",
			ErrInvalidParams, p.BaseFeeRate, MaxBaseFeeRate)
	case p.MinRelayFee < 0 || p.MinRelayFee > MaxBaseFeeRate:
		return nil, fmt.Errorf("%w: minimum relay fee %d sat/kvB", ErrInvalidParams, p.MinRelayFee)
	case p.CancelFeeMultiplierPct < pctDivisor || p.CancelFeeMultiplierPct > maxMultiplierPct ||
		p.IncrementalRelayFee < 0 || p.IncrementalRelayFee > MaxBaseFeeRate:
		return nil, fmt.Errorf("%w: cancel multiplier %d%% or incremental relay fee %d sat/kvB",
			ErrInvalidParams, p.CancelFeeMultiplierPct, p.IncrementalRelayFee)
	case uint64(p.SigningHeight)+uint64(p.CancelAfterBlocks) > maxLockTime:
		return nil, fmt.Errorf("%w: lock time %d+%d is not a block height",
			ErrInvalidParams, p.SigningHeight, p.CancelAfterBlocks)
	}

	// the batch, without any cancel it may carry, is the base of the draft and of the fee floor
	base := *b
	base.Cancel = nil

	if err := base.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidParams, err)
	}

	// cancel_b must not become final before b's own lock time, or it could never replace b
	if uint64(p.SigningHeight)+uint64(p.CancelAfterBlocks) <= uint64(b.Tx.LockTime) {
		return nil, fmt.Errorf("%w: cancel lock time %d+%d does not exceed the lock time %d of the batch",
			ErrInvalidParams, p.SigningHeight, p.CancelAfterBlocks, b.Tx.LockTime)
	}

	feeB, err := batchFee(&base)
	if err != nil {
		return nil, err
	}

	cancel := wire.NewMsgTx(wallet.BatchTxVersion)
	cancel.LockTime = p.SigningHeight + p.CancelAfterBlocks

	var feeIn int64

	for i, in := range b.Tx.TxIn {
		if b.Groups[i] != wallet.GroupFee {
			continue
		}

		spend := wire.NewTxIn(&in.PreviousOutPoint, nil, nil)
		spend.Sequence = BatchSequence

		cancel.AddTxIn(spend)

		feeIn += b.Amounts[i]
	}

	if len(cancel.TxIn) == 0 {
		return nil, fmt.Errorf("%w: the batch has no fee input to cancel with", ErrInvalidParams)
	}

	feeDust := DustThreshold(b.Fee.PkScript())

	if feeIn < AnchorValue+feeDust {
		return nil, fmt.Errorf("%w: the fee inputs hold %d sat, cancel_b needs its anchor of %d sat and a fee"+
			" change of at least %d sat", ErrFeePoolInsufficient, feeIn, AnchorValue, feeDust)
	}

	// the draft pays no fee; output values do not change the size
	cancel.AddTxOut(wire.NewTxOut(feeIn-AnchorValue, b.Fee.PkScript()))
	cancel.AddTxOut(wire.NewTxOut(AnchorValue, AnchorScript()))
	cancel.AddTxOut(wire.NewTxOut(0, CancelTagScript(p.BatchID)))

	base.Cancel = cancel

	_, vsize, err := base.SignedVSize()
	if err != nil {
		return nil, fmt.Errorf("measure cancel_b: %w", err)
	}

	fee := max(
		feeCeil(vsize, p.BaseFeeRate, p.CancelFeeMultiplierPct),
		feeAtRate(vsize, p.MinRelayFee),
		feeB+feeAtRate(vsize, p.IncrementalRelayFee),
	)

	change := feeIn - AnchorValue - fee
	if change < feeDust {
		return nil, fmt.Errorf("%w: cancel_b pays %d sat (batch fee %d sat) and the fee inputs hold %d sat, the anchor"+
			" of %d sat and a fee change of at least %d sat do not fit",
			ErrFeePoolInsufficient, fee, feeB, feeIn, AnchorValue, feeDust)
	}

	cancel.TxOut[0].Value = change

	return cancel, nil
}

// batchFee returns what b pays: the amounts of its inputs minus its outputs.
func batchFee(b *wallet.Batch) (int64, error) {
	if len(b.Amounts) != len(b.Tx.TxIn) {
		return 0, fmt.Errorf("%w: %d amounts for %d inputs", ErrInvalidParams, len(b.Amounts), len(b.Tx.TxIn))
	}

	var in, out int64

	for _, a := range b.Amounts {
		in += a
	}

	for _, o := range b.Tx.TxOut {
		out += o.Value
	}

	if out > in {
		return 0, fmt.Errorf("%w: the batch pays %d sat but spends %d sat", ErrInvalidParams, out, in)
	}

	return in - out, nil
}

// Fees returns what b and cancel_b (0 without one) pay in fees, in satoshis.
func Fees(b *wallet.Batch) (fee, cancelFee int64, err error) {
	if b == nil || b.Tx == nil {
		return 0, 0, fmt.Errorf("%w: no batch", ErrInvalidParams)
	}

	if err := b.Validate(); err != nil {
		return 0, 0, fmt.Errorf("%w: %w", ErrInvalidParams, err)
	}

	if fee, err = batchFee(b); err != nil {
		return 0, 0, err
	}

	if b.Cancel == nil {
		return fee, 0, nil
	}

	var in, out int64

	for i, g := range b.Groups {
		if g == wallet.GroupFee {
			in += b.Amounts[i]
		}
	}

	for _, o := range b.Cancel.TxOut {
		out += o.Value
	}

	if out > in {
		return 0, 0, fmt.Errorf("%w: cancel_b pays %d sat but spends %d sat", ErrInvalidParams, out, in)
	}

	return fee, in - out, nil
}
