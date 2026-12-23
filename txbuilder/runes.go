package txbuilder

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"slices"

	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/runes"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
)

// RunePostage is the value in satoshis of an output that carries runes: the dust limit of a P2TR output.
const RunePostage = 330

var (
	// ErrInsufficientRunes means the bridging UTXOs carry less of the rune than the receivers get.
	ErrInsufficientRunes = errors.New("insufficient runes")
	// ErrRuneAllocation means the transaction would not leave the runes where they have to be.
	ErrRuneAllocation = errors.New("wrong rune allocation")
)

// RuneReceiver is a payout of the rune to a P2TR scriptPubKey, in an output of RunePostage satoshis.
type RuneReceiver struct {
	PkScript []byte
	Amount   runes.Uint128
}

// RunesParams is what a batch needs to know about the bridged rune. With it, UTXOs that carry the rune
// are only spent to pay RuneReceivers, when they are reserved or required, or as fee inputs, and always
// with a runestone that sends what is left to the bridging address.
type RunesParams struct {
	ID runes.RuneID
	// Balances are the amounts of the rune at the UTXOs of BatchParams, from the validator's own
	// indexer. It must have every one that carries the rune: the runes of a UTXO that is missing here
	// can go to a receiver.
	Balances map[wire.OutPoint]runes.Uint128
	// Receivers are aggregated per scriptPubKey and sorted by it, apart from BatchParams.Receivers.
	Receivers []RuneReceiver
	// MaxRunestoneSize is the largest script of the runestone output in bytes; 0 for no other limit than
	// the size of the batch. Nodes before Bitcoin Core 30 do not relay a batch with a runestone at all, as
	// it has two OP_RETURN outputs.
	MaxRunestoneSize int
}

func (p *RunesParams) amount(op wire.OutPoint) runes.Uint128 {
	if p == nil {
		return runes.Uint128{}
	}

	return p.Balances[op]
}

func (p *RunesParams) carries(u provider.Utxo) bool {
	return !p.amount(u.OutPoint).IsZero()
}

// split returns the UTXOs without and with the rune, in their order.
func (p *RunesParams) split(utxos []provider.Utxo) (plain, bearing []provider.Utxo) {
	for _, u := range utxos {
		if p.carries(u) {
			bearing = append(bearing, u)
		} else {
			plain = append(plain, u)
		}
	}

	return plain, bearing
}

// sortByAmount sorts UTXOs by the amount of the rune, largest first, ties by outpoint.
func (p *RunesParams) sortByAmount(utxos []provider.Utxo) {
	slices.SortFunc(utxos, func(a, b provider.Utxo) int {
		return cmp.Or(p.amount(b.OutPoint).Cmp(p.amount(a.OutPoint)), compareOutPoints(a.OutPoint, b.OutPoint))
	})
}

// aggregate merges the receivers per script and sorts them by it.
func (p *RunesParams) aggregate(bridge, fee []byte) ([]RuneReceiver, error) {
	if p == nil {
		return nil, nil
	}

	sorted := slices.Clone(p.Receivers)
	slices.SortStableFunc(sorted, func(a, b RuneReceiver) int { return bytes.Compare(a.PkScript, b.PkScript) })

	out := make([]RuneReceiver, 0, len(sorted))

	for _, r := range sorted {
		switch {
		case !txscript.IsPayToTaproot(r.PkScript):
			return nil, fmt.Errorf("%w: rune receiver %x is not a P2TR script", ErrNonStandardScript, r.PkScript)
		case bytes.Equal(r.PkScript, bridge) || bytes.Equal(r.PkScript, fee):
			return nil, fmt.Errorf("%w: rune receiver %x is the bridging or the fee address", ErrInvalidParams, r.PkScript)
		case r.Amount.IsZero():
			return nil, fmt.Errorf("%w: rune receiver %x gets nothing", ErrInvalidParams, r.PkScript)
		}

		if last := len(out) - 1; last >= 0 && bytes.Equal(out[last].PkScript, r.PkScript) {
			sum, fits := out[last].Amount.Add(r.Amount)
			if !fits {
				return nil, fmt.Errorf("%w: rune amounts overflow", ErrInvalidParams)
			}

			out[last].Amount = sum

			continue
		}

		out = append(out, RuneReceiver{PkScript: bytes.Clone(r.PkScript), Amount: r.Amount})
	}

	return out, nil
}

// selectInputs returns the UTXOs with the largest amounts, as few as cover the receivers together with
// the reserved ones.
func (p *RunesParams) selectInputs(
	bearing, reserved []provider.Utxo, receivers []RuneReceiver,
) ([]provider.Utxo, error) {
	if len(receivers) == 0 {
		return nil, nil
	}

	amounts := make([]runes.Uint128, len(receivers))
	for i, r := range receivers {
		amounts[i] = r.Amount
	}

	balances := make([]runes.Uint128, len(reserved))
	for i, u := range reserved {
		balances[i] = p.amount(u.OutPoint)
	}

	need, needFits := sumRunes(amounts...)
	have, fits := sumRunes(balances...)

	if !needFits || !fits {
		return nil, fmt.Errorf("%w: rune amounts overflow", ErrInvalidParams)
	}

	bearing = slices.Clone(bearing)
	p.sortByAmount(bearing)

	count := 0
	for ; have.Cmp(need) < 0; count++ {
		if count == len(bearing) {
			return nil, fmt.Errorf("%w: the bridging address offers %s of %s, the batch needs %s",
				ErrInsufficientRunes, have, p.ID, need)
		}

		if have, fits = sumRunes(have, p.amount(bearing[count].OutPoint)); !fits {
			return nil, fmt.Errorf("%w: rune balances overflow", ErrInvalidParams)
		}
	}

	return bearing[:count], nil
}

// sumRunes returns the sum, and false when it does not fit 128 bits.
func sumRunes(amounts ...runes.Uint128) (sum runes.Uint128, fits bool) {
	fits = true

	for i := 0; i < len(amounts) && fits; i++ {
		sum, fits = sum.Add(amounts[i])
	}

	return sum, fits
}

// runeOutputs are the outputs that a batch has only because an input carries the rune.
type runeOutputs struct {
	// runestone is the script with one edict per rune receiver and the change output as the pointer.
	runestone []byte
	// change is the index of the bridging output that gets the rest of the runes.
	change int
}

// runeOutputs returns nil when none of the inputs carries the rune. first is the index of the output of
// the first rune receiver.
func (c *config) runeOutputs(first int, receivers []RuneReceiver, inputs ...[]provider.Utxo) (*runeOutputs, error) {
	if !slices.ContainsFunc(inputs, func(utxos []provider.Utxo) bool {
		return slices.ContainsFunc(utxos, c.Runes.carries)
	}) {
		return nil, nil //nolint:nilnil // a batch without runes is not an error
	}

	change := first + len(receivers)
	pointer := uint32(change) //nolint:gosec // bounded by the size of a transaction

	stone := runes.Runestone{Pointer: &pointer}
	for i, r := range receivers {
		//nolint:gosec // bounded by the size of a transaction
		stone.Edicts = append(stone.Edicts, runes.Edict{ID: c.Runes.ID, Amount: r.Amount, Output: uint32(first + i)})
	}

	script, err := stone.Script()
	if err != nil {
		return nil, fmt.Errorf("%w: runestone: %w", ErrInvalidParams, err)
	}

	if limit := c.Runes.MaxRunestoneSize; limit > 0 && len(script) > limit {
		return nil, fmt.Errorf("%w: the runestone for %d rune receivers takes %d bytes, the limit is %d",
			ErrTooManyOutputs, len(receivers), len(script), limit)
	}

	return &runeOutputs{runestone: script, change: change}, nil
}

// size returns the number of the outputs and their virtual size, and the value they need.
func (o *runeOutputs) size() (count, vsize int, value int64) {
	if o == nil {
		return 0, 0, 0
	}

	return 2, p2trOutputVSize + OutputVSize(o.runestone), RunePostage
}

// BuildRunesConsolidation is BuildConsolidation for the bridging UTXOs that carry the rune of p.Runes:
// those with the largest amounts are merged into one output of RunePostage satoshis, and the satoshis
// above that go to a plain bridging change output.
func BuildRunesConsolidation(p BatchParams, maxBridgingInputs int) (*wallet.Batch, error) {
	if p.Runes == nil {
		return nil, fmt.Errorf("%w: no rune", ErrInvalidParams)
	}

	return buildConsolidation(p, maxBridgingInputs, true)
}

// CheckRuneAllocation checks that a batch pays the rune receivers of p and nobody else, from the balances
// of p. A validator calls it before signing, with the balances of its own indexer; BuildBatch calls it for
// every batch it returns.
//
// The batch must be valid (see wallet.Batch.Validate, which runs the allocation), have exactly the runes of
// p at its inputs, and one edict per receiver, with its amount. The rest goes to the bridging address.
func CheckRuneAllocation(b *wallet.Batch, p *RunesParams) error {
	if p == nil || b == nil {
		return fmt.Errorf("%w: no batch or no rune", ErrInvalidParams)
	}

	if err := b.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrRuneAllocation, err)
	}

	if !sameRunes(b.Runes, p.atInputs(b.Tx)) {
		return fmt.Errorf("%w: the batch has other runes at its inputs", ErrRuneAllocation)
	}

	receivers, err := p.aggregate(b.Bridge.PkScript(), b.Fee.PkScript())
	if err != nil {
		return err
	}

	var edicts []runes.Edict
	if stone, _ := runes.Decipher(b.Tx); stone != nil {
		edicts = stone.Edicts
	}

	// Validate has made sure that every output with an edict gets the amount of it
	for _, edict := range edicts {
		i := slices.IndexFunc(receivers, func(r RuneReceiver) bool {
			return bytes.Equal(r.PkScript, b.Tx.TxOut[edict.Output].PkScript)
		})
		if i < 0 {
			return fmt.Errorf("%w: output %d gets %s and is not a receiver", ErrRuneAllocation, edict.Output, edict.Amount)
		}

		if receivers[i].Amount != edict.Amount {
			return fmt.Errorf("%w: output %d gets %s instead of %s", ErrRuneAllocation, edict.Output, edict.Amount,
				receivers[i].Amount)
		}

		receivers = slices.Delete(receivers, i, i+1)
	}

	if len(receivers) > 0 {
		return fmt.Errorf("%w: %d receivers get nothing", ErrRuneAllocation, len(receivers))
	}

	return nil
}

// atInputs returns the runes at the inputs of a transaction for the record of the batch, nil for none.
func (p *RunesParams) atInputs(tx *wire.MsgTx) *wallet.BatchRunes {
	if p == nil {
		return nil
	}

	amounts := make([]runes.Uint128, len(tx.TxIn))
	found := false

	for i, in := range tx.TxIn {
		amounts[i] = p.amount(in.PreviousOutPoint)
		found = found || !amounts[i].IsZero()
	}

	if !found {
		return nil
	}

	return &wallet.BatchRunes{ID: p.ID, Amounts: amounts}
}

func sameRunes(a, b *wallet.BatchRunes) bool {
	if a == nil || b == nil {
		return a == b
	}

	return a.ID == b.ID && slices.Equal(a.Amounts, b.Amounts)
}
