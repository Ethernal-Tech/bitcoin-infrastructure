package sendtx

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/btcsuite/btcd/wire/v2"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/runes"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
)

// RunesChangeOutputIndex is the output of a transaction made by CreateRunesBridgingTx that returns to the
// sender all runes that are not bridged. The outputs before it are those of CreateBridgingTx.
const RunesChangeOutputIndex = 2

// ErrInsufficientRunes means the UTXOs of the sender carry less of the rune than the request bridges.
var ErrInsufficientRunes = errors.New("insufficient runes")

// RunesBridgingTxDto describes a deposit of a rune.
type RunesBridgingTxDto struct {
	// BridgingTxDto is the request. Amount must be zero: the receiver gets RuneAmount of the rune. The
	// bridge output holds txbuilder.RunePostage + BridgingFee + OperationFee satoshis.
	BridgingTxDto

	RuneID     runes.RuneID
	RuneAmount runes.Uint128
	// RuneUtxos are the runes at the UTXOs of the sender, all of them and not only RuneID, as an index of
	// the Runes protocol (ord) reports them. They are spent only for RuneID. An UTXO that is missing here
	// can be spent for the fee; its runes return to the sender too.
	RuneUtxos map[wire.OutPoint]runes.Balances
}

// CreateRunesBridgingTx builds the unsigned deposit of a rune for a user's wallet to sign.
//
// The first inputs carry the rune, those with the largest amounts first; the others pay the Bitcoin fee.
// Outputs are, in this order: the bridge address (BridgeOutputIndex), the OP_RETURN with the SKY note
// (NoteOutputIndex), an output to the sender for the runes that are not bridged (RunesChangeOutputIndex),
// the runestone, and the change when it is not dust. The bridge address gets exactly RuneAmount, and every
// other rune of the inputs stays with the sender.
//
// The transaction has two OP_RETURN outputs, which nodes before Bitcoin Core 30 do not relay: broadcast it
// through a newer node and not through the user's wallet.
func CreateRunesBridgingTx(ctx context.Context, p provider.ITxProvider, dto RunesBridgingTxDto) (*Tx, error) {
	if dto.Amount != 0 {
		return nil, errors.New("amount must be zero: the rune amount is bridged")
	}

	if dto.RuneAmount.IsZero() {
		return nil, errors.New("rune amount must be positive")
	}

	dto.Amount = txbuilder.RunePostage

	from, outputs, err := noteOutputs(dto.BridgingTxDto, TypeBridge)
	if err != nil {
		return nil, err
	}

	change := uint32(RunesChangeOutputIndex)
	stone := runes.Runestone{
		Edicts:  []runes.Edict{{ID: dto.RuneID, Amount: dto.RuneAmount, Output: BridgeOutputIndex}},
		Pointer: &change,
	}

	script, err := stone.Script()
	if err != nil {
		return nil, fmt.Errorf("runestone: %w", err)
	}

	outputs = append(outputs,
		txbuilder.Output{PkScript: from.script, Value: max(txbuilder.RunePostage, txbuilder.DustThreshold(from.script))},
		txbuilder.Output{PkScript: script})

	utxos, err := listUtxos(ctx, p, from, dto.ExcludedUtxos)
	if err != nil {
		return nil, err
	}

	carriers, err := dto.selectCarriers(utxos)
	if err != nil {
		return nil, err
	}

	tx, err := buildPSBT(ctx, p, from, outputs, utxoSet{
		required: carriers,
		others:   without(utxos, slices.Collect(maps.Keys(dto.RuneUtxos))),
	}, dto.feeParams())
	if err != nil {
		return nil, err
	}

	return tx, dto.checkAllocation(tx.Packet.UnsignedTx)
}

// selectCarriers returns the UTXOs with the largest amounts of the rune, as few as cover the request.
func (dto *RunesBridgingTxDto) selectCarriers(utxos []provider.Utxo) ([]provider.Utxo, error) {
	amount := func(u provider.Utxo) runes.Uint128 { return dto.RuneUtxos[u.OutPoint][dto.RuneID] }

	carriers := slices.DeleteFunc(slices.Clone(utxos), func(u provider.Utxo) bool {
		return amount(u).IsZero() || (!u.Confirmed && !dto.AllowUnconfirmed)
	})

	slices.SortFunc(carriers, func(a, b provider.Utxo) int {
		return cmp.Or(amount(b).Cmp(amount(a)),
			cmp.Compare(a.OutPoint.String(), b.OutPoint.String()))
	})

	var have runes.Uint128

	for i, u := range carriers {
		sum, fits := have.Add(amount(u))
		if !fits {
			return nil, errors.New("rune balances overflow")
		}

		if have = sum; have.Cmp(dto.RuneAmount) >= 0 {
			return carriers[:i+1], nil
		}
	}

	return nil, fmt.Errorf("%w: have %s of %s, need %s", ErrInsufficientRunes, have, dto.RuneID, dto.RuneAmount)
}

// checkAllocation makes sure that the bridge gets the amount of the request and nothing else.
func (dto *RunesBridgingTxDto) checkAllocation(tx *wire.MsgTx) error {
	result, err := runes.Simulate(tx, dto.RuneUtxos, runes.ChainEffects{})
	if err != nil {
		return fmt.Errorf("rune allocation: %w", err)
	}

	bridged := result.Outputs[BridgeOutputIndex]
	if len(result.Burned) > 0 || len(bridged) != 1 || bridged[dto.RuneID] != dto.RuneAmount {
		return fmt.Errorf("rune allocation: the bridge gets %v and %v are burned", bridged, result.Burned)
	}

	return nil
}
