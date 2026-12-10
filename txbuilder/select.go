package txbuilder

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
)

// selectBridging picks the bridging inputs of a batch with the greedy algorithm of the Cardano
// batcher, over the UTXOs in their canonical order (by outpoint):
//
//   - UTXOs are added one by one until their sum reaches need;
//   - when the input limit is reached before that, the smallest chosen UTXO is dropped for the
//     next one, so the result holds the largest values the walk has seen;
//   - once need is covered, further UTXOs are added (consolidation padding) until the batch has
//     minInputs bridging inputs, as far as the limit and the supply of UTXOs allow.
//
// Added on top of the Cardano algorithm, an effective value check: a UTXO whose value does not
// exceed minValue, the fee its input adds, costs more than it is worth and is never chosen.
//
// reserved UTXOs are spent whatever their value and count toward need and toward the limit.
// utxos must be sorted by outpoint and must not contain a reserved one. The result is sorted by
// outpoint, reserved ones included. Every choice has an explicit total tie-break (value, then
// outpoint), so the result depends only on the arguments.
func selectBridging(
	utxos, reserved []provider.Utxo, need int64, maxInputs, minInputs int, minValue int64,
) ([]provider.Utxo, error) {
	var reservedSum int64

	for _, u := range reserved {
		sum, err := addAmounts(reservedSum, u.Value)
		if err != nil {
			return nil, err
		}

		reservedSum = sum
	}

	if len(reserved) > maxInputs {
		return nil, fmt.Errorf("%w: %d reserved inputs, the limit is %d", ErrTooManyInputs, len(reserved), maxInputs)
	}

	slots := maxInputs - len(reserved)
	chosen := make([]int, 0, min(slots, len(utxos))) // indexes into utxos
	sum := reservedSum
	covered := sum >= need

	for i := 0; i < len(utxos) && !covered && slots > 0; i++ {
		if utxos[i].Value <= minValue {
			continue
		}

		chosen = append(chosen, i)
		sum += utxos[i].Value

		if sum >= need {
			covered = true

			break
		}

		if len(chosen) == slots {
			smallest := smallestChosen(utxos, chosen)
			sum -= utxos[chosen[smallest]].Value
			chosen = slices.Delete(chosen, smallest, smallest+1)
		}
	}

	if !covered {
		return nil, shortfallError(utxos, reservedSum, need, minValue, slots)
	}

	chosen = pad(utxos, chosen, slots, minInputs-len(reserved), minValue)

	out := make([]provider.Utxo, 0, len(reserved)+len(chosen))
	out = append(out, reserved...)

	for _, i := range chosen {
		out = append(out, utxos[i])
	}

	slices.SortFunc(out, func(a, b provider.Utxo) int { return compareOutPoints(a.OutPoint, b.OutPoint) })

	return out, nil
}

// smallestChosen returns the position in chosen of the UTXO with the lowest value; of equal
// values, the one with the lowest outpoint (the walk is in outpoint order, so that is the
// earliest).
func smallestChosen(utxos []provider.Utxo, chosen []int) int {
	best := 0

	for pos := 1; pos < len(chosen); pos++ {
		if utxos[chosen[pos]].Value < utxos[chosen[best]].Value {
			best = pos
		}
	}

	return best
}

// pad adds unchosen, economic UTXOs in canonical order until there are want of them or the
// slots are used.
func pad(utxos []provider.Utxo, chosen []int, slots, want int, minValue int64) []int {
	if want <= len(chosen) {
		return chosen
	}

	taken := make([]bool, len(utxos))
	for _, i := range chosen {
		taken[i] = true
	}

	for i := 0; i < len(utxos) && len(chosen) < min(want, slots); i++ {
		if !taken[i] && utxos[i].Value > minValue {
			chosen = append(chosen, i)
		}
	}

	return chosen
}

// shortfallError tells a UTXO set that is too poor (ErrInsufficientFunds) from one that is rich
// enough but not within the input limit (ErrTooManyInputs).
func shortfallError(utxos []provider.Utxo, reservedSum, need, minValue int64, slots int) error {
	total := reservedSum
	economic := make([]int64, 0, len(utxos))

	for _, u := range utxos {
		if u.Value > minValue {
			economic = append(economic, u.Value)
			total += u.Value
		}
	}

	if total < need {
		return fmt.Errorf("%w: the bridging address offers %d sat, the batch needs %d sat",
			ErrInsufficientFunds, total, need)
	}

	slices.SortFunc(economic, func(a, b int64) int { return cmp.Compare(b, a) })

	best := reservedSum
	for _, v := range economic[:min(slots, len(economic))] {
		best += v
	}

	return fmt.Errorf("%w: the %d largest bridging inputs allowed hold %d sat, the batch needs %d sat",
		ErrTooManyInputs, slots, best, need)
}
