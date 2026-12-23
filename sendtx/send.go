package sendtx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
)

// SendReceiver is a payee of a generic transfer.
type SendReceiver struct {
	Addr string
	// Amount is in satoshis.
	Amount uint64
}

// SendTxDto describes a generic transfer, used to fund test accounts and for the like.
type SendTxDto struct {
	Network common.Network
	// SenderAddr pays, and gets the change.
	SenderAddr string
	// SenderTaprootKey is the optional x-only internal key of a P2TR sender; see BridgingTxDto.
	SenderTaprootKey []byte
	// Receivers are paid in order; at least one is needed.
	Receivers []SendReceiver
	// Data is an optional payload (1..MaxNoteSize bytes) put in an OP_RETURN output after the
	// receivers.
	Data []byte
	// SenderRedeemScript is as in BridgingTxDto.
	SenderRedeemScript []byte
	// FeeRate, MaxFeeRate, ConfTarget and AllowUnconfirmed are as in BridgingTxDto.
	FeeRate          provider.FeeRate
	MaxFeeRate       provider.FeeRate
	ConfTarget       int
	AllowUnconfirmed bool
	// ExcludedUtxos are never spent; see BridgingTxDto.
	ExcludedUtxos []wire.OutPoint
}

// CreateSendTx builds an unsigned PSBT that pays the receivers from the UTXOs of the sender, with
// the change going back to the sender.
func CreateSendTx(ctx context.Context, p provider.ITxProvider, dto SendTxDto) (*Tx, error) {
	if len(dto.Receivers) == 0 {
		return nil, errors.New("no receivers")
	}

	from, err := newSender(dto.Network, dto.SenderAddr, dto.SenderTaprootKey, dto.SenderRedeemScript)
	if err != nil {
		return nil, err
	}

	outputs := make([]txbuilder.Output, 0, len(dto.Receivers)+1)

	for i, r := range dto.Receivers {
		if r.Amount == 0 || r.Amount > math.MaxInt64 {
			return nil, fmt.Errorf("receiver %d: invalid amount %d", i, r.Amount)
		}

		script, err := wallet.PkScriptFromAddress(r.Addr, dto.Network)
		if err != nil {
			return nil, fmt.Errorf("receiver %d: %w", i, err)
		}

		outputs = append(outputs, txbuilder.Output{PkScript: script, Value: int64(r.Amount)})
	}

	if len(dto.Data) != 0 {
		if bytes.Contains(dto.Data, Magic[:]) {
			return nil, errors.New("data must not contain the SKY magic: it would look like a deposit note")
		}

		if len(dto.Data) > MaxNoteSize {
			return nil, fmt.Errorf("data is %d bytes, more than %d", len(dto.Data), MaxNoteSize)
		}

		script, err := txscript.NewScriptBuilder().AddOp(txscript.OP_RETURN).AddData(dto.Data).Script()
		if err != nil {
			return nil, fmt.Errorf("data script: %w", err)
		}

		outputs = append(outputs, txbuilder.Output{PkScript: script})
	}

	utxos, err := listUtxos(ctx, p, from, dto.ExcludedUtxos)
	if err != nil {
		return nil, err
	}

	return buildPSBT(ctx, p, from, outputs, utxoSet{others: utxos}, feeParams{
		rate: dto.FeeRate, maxRate: dto.MaxFeeRate, confTarget: dto.ConfTarget, allowUnconfirmed: dto.AllowUnconfirmed,
	})
}
