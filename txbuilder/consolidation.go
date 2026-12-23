package txbuilder

import (
	"cmp"
	"errors"
	"fmt"
	"slices"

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
//
// With Runes set, UTXOs that carry the rune are left out: BuildRunesConsolidation merges those.
func BuildConsolidation(p BatchParams, maxBridgingInputs int) (*wallet.Batch, error) {
	return buildConsolidation(p, maxBridgingInputs, false)
}

func buildConsolidation(p BatchParams, maxBridgingInputs int, withRunes bool) (*wallet.Batch, error) {
	cfg, err := p.normalize(false)
	if err != nil {
		return nil, err
	}

	if cfg.Runes != nil {
		noReceivers := *cfg.Runes
		noReceivers.Receivers = nil
		cfg.Runes = &noReceivers
	}

	bridging, _, required, fees, err := prepareUtxos(cfg.BatchParams)
	if err != nil {
		return nil, err
	}

	bridging, bearing := cfg.Runes.split(bridging)
	if withRunes {
		bridging = bearing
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

	if withRunes {
		cfg.Runes.sortByAmount(bridging)
	}

	var poolErr error
	if len(required) == 0 && len(fees) == 0 {
		poolErr = fmt.Errorf("%w: the fee address has no UTXO", ErrFeePoolInsufficient)
	}

	for extra := 0; extra <= cfg.MaxFeeUtxoCount && extra <= len(fees); extra++ {
		if len(required) == 0 && extra == 0 {
			continue
		}

		feeIns := append(slices.Clone(required), fees[:extra]...)

		// all of the bridging inputs carry the rune, or none
		runeOuts, err := cfg.runeOutputs(0, nil, bridging[:1], feeIns)
		if err != nil {
			return nil, err
		}

		runeCount, runeVSize, _ := runeOuts.size()

		outputs := consolidationOutputs + runeCount
		limit := min(maxInputs(p2trOutputVSize*2+runeVSize, outputs, len(feeIns)*cfg.feeWU, cfg.batchWU),
			wallet.MaxWitnessSignatures)
		if maxBridgingInputs > 0 {
			limit = min(limit, maxBridgingInputs)
		}

		// a batch that is too large once signed is retried with fewer inputs
		for count := min(limit, len(bridging)); count >= 2; count-- {
			batch, err := cfg.assemble(nil, sortedByOutPoint(bridging[:count]), feeIns, 0, runeOuts)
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
