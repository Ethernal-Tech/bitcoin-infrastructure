package txbuilder

import (
	"cmp"
	"errors"
	"fmt"
	"slices"

	"github.com/btcsuite/btcd/wire/v2"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
)

// consolidationOutputs counts every output of a consolidation: one bridging change, one fee
// change, the anchor and the tag.
const consolidationOutputs = 4

// ErrNothingToConsolidate means the bridging address holds fewer than two UTXOs, or no two of
// them fit one batch.
var ErrNothingToConsolidate = errors.New("nothing to consolidate")

// BuildConsolidation builds a batch and its pre-signed cancel that pay no receiver: the largest
// bridging UTXOs, as many as one batch can spend (the TRUC size limit, the witness limit and
// maxBridgingInputs when it is above zero), go to a single bridging change output. It is the way
// out when a payout cannot be funded within an input cap: the next payout finds the merged coin.
//
// It takes the same BatchParams as BuildBatch and ignores Receivers, FeeReceivers,
// ReservedBridgingInputs and MinBridgingInputs. The bridging address loses nothing (the change is
// exactly the sum of its inputs) and the network fee comes only from the fee inputs: the required
// ones (RequiredFeeInputs) are always spent, further ones (FeeUtxos, largest first, up to
// MaxFeeUtxoCount) are added only while the fee pool cannot pay the batch and its cancel. The
// result is deterministic and has the same shape, tag, lock times and cancel as a payout batch.
// Errors wrap ErrNothingToConsolidate, ErrFeePoolInsufficient or the errors of BuildBatch.
func BuildConsolidation(p BatchParams, maxBridgingInputs int) (*wallet.Batch, error) {
	cfg, err := p.normalize(false)
	if err != nil {
		return nil, err
	}

	bridging, _, required, fees, err := prepareUtxos(cfg.BatchParams)
	if err != nil {
		return nil, err
	}

	if len(bridging) < 2 {
		return nil, fmt.Errorf("%w: %d bridging UTXOs", ErrNothingToConsolidate, len(bridging))
	}

	// largest first: they are what the next payout needs; ties by outpoint
	slices.SortFunc(bridging, func(a, b provider.Utxo) int {
		if c := cmp.Compare(b.Value, a.Value); c != 0 {
			return c
		}

		return compareOutPoints(a.OutPoint, b.OutPoint)
	})

	var poolErr error
	if len(required) == 0 && len(fees) == 0 {
		poolErr = fmt.Errorf("%w: the fee address has no UTXO", ErrFeePoolInsufficient)
	}

	for extra := 0; extra <= cfg.MaxFeeUtxoCount && extra <= len(fees); extra++ {
		if len(required) == 0 && extra == 0 {
			continue
		}

		feeIns := append(slices.Clone(required), fees[:extra]...)

		limit := min(maxInputs(p2trOutputVSize*2, consolidationOutputs, len(feeIns)*cfg.feeWU, cfg.batchWU),
			wallet.MaxWitnessSignatures)
		if maxBridgingInputs > 0 {
			limit = min(limit, maxBridgingInputs)
		}

		// a batch that is too large once signed is retried with fewer inputs
		for count := min(limit, len(bridging)); count >= 2; count-- {
			batch, err := cfg.assembleConsolidation(bridging[:count], feeIns)
			if err == nil {
				return batch, nil
			}

			if errors.Is(err, ErrFeePoolInsufficient) {
				poolErr = err

				break
			}

			if !errors.Is(err, wallet.ErrInvalidBatch) {
				return nil, err
			}
		}
	}

	if poolErr != nil {
		return nil, poolErr
	}

	return nil, fmt.Errorf("%w: the inputs do not fit one batch", ErrNothingToConsolidate)
}

// assembleConsolidation builds b and cancel_b for the chosen inputs. As in assemble, the signed
// size does not depend on the values of the outputs, so one measurement of a draft whose fee
// change pays no fee fixes the fee.
func (c *config) assembleConsolidation(bridgingIns, feeIns []provider.Utxo) (*wallet.Batch, error) {
	bridgingIn, feeIn := sumValues(bridgingIns), sumValues(feeIns)

	if dust := DustThreshold(c.Bridge.PkScript()); bridgingIn < dust {
		return nil, fmt.Errorf("%w: the bridging inputs hold %d sat, below the dust limit of %d sat",
			ErrInsufficientFunds, bridgingIn, dust)
	}

	feeDust := DustThreshold(c.Fee.PkScript())
	if feeIn < AnchorValue+feeDust {
		return nil, fmt.Errorf("%w: %d sat of fee inputs do not cover the anchor and a fee change",
			ErrFeePoolInsufficient, feeIn)
	}

	batch := &wallet.Batch{Tx: wire.NewMsgTx(wallet.BatchTxVersion), Bridge: c.Bridge, Fee: c.Fee}
	batch.Tx.LockTime = c.Height

	for _, group := range []struct {
		utxos []provider.Utxo
		group wallet.InputGroup
	}{{sortedByOutPoint(bridgingIns), wallet.GroupBridging}, {sortedByOutPoint(feeIns), wallet.GroupFee}} {
		for _, u := range group.utxos {
			in := wire.NewTxIn(&u.OutPoint, nil, nil)
			in.Sequence = BatchSequence

			batch.Tx.AddTxIn(in)
			batch.Amounts = append(batch.Amounts, u.Value)
			batch.Groups = append(batch.Groups, group.group)
		}
	}

	batch.Tx.AddTxOut(wire.NewTxOut(bridgingIn, c.Bridge.PkScript()))

	feeChangeIndex := len(batch.Tx.TxOut)

	batch.Tx.AddTxOut(wire.NewTxOut(feeIn-AnchorValue, c.Fee.PkScript()))
	batch.Tx.AddTxOut(wire.NewTxOut(AnchorValue, AnchorScript()))
	batch.Tx.AddTxOut(wire.NewTxOut(0, BatchTagScript(c.BatchID)))

	vsize, _, err := batch.SignedVSize()
	if err != nil {
		return nil, fmt.Errorf("measure consolidation: %w", err)
	}

	fee := max(feeCeil(vsize, c.BaseFeeRate, c.BatchFeeMultiplierPct), feeAtRate(vsize, c.MinRelayFee))

	if feeIn-AnchorValue-fee < feeDust {
		return nil, fmt.Errorf("%w: a fee of %d sat leaves %d sat of the fee inputs",
			ErrFeePoolInsufficient, fee, feeIn)
	}

	batch.Tx.TxOut[feeChangeIndex].Value = feeIn - AnchorValue - fee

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
		return nil, fmt.Errorf("validate consolidation: %w", err)
	}

	return batch, nil
}
