package sendtx

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
)

// Output indexes of a deposit transaction made by CreateBridgingTx.
const (
	// BridgeOutputIndex is the output that pays the bridge address.
	BridgeOutputIndex = 0
	// NoteOutputIndex is the OP_RETURN output with the SKY note.
	NoteOutputIndex = 1
)

// BridgingTxDto describes a deposit.
type BridgingTxDto struct {
	Network common.Network
	// SenderAddr is the address of the user, who pays and gets the change. Its UTXOs are the
	// inputs, and the script of the first one is where a refund goes.
	SenderAddr string
	// SenderTaprootKey is the optional 32-byte x-only internal key when SenderAddr is a P2TR
	// address; it is put in the PSBT inputs for wallets that need it. It must produce the
	// address (a key-path-only output, tweaked with no script tree).
	SenderTaprootKey []byte
	// SenderRedeemScript is the redeem script of a P2SH sender, required then and only then; it
	// must be the P2WPKH script behind the address (nested segwit).
	SenderRedeemScript []byte
	// BridgeAddr is the address of the bridge.
	BridgeAddr string
	// DstChainID is the destination chain, numbered as in the bridge contracts.
	DstChainID uint8
	// Receiver is the single receiver on the destination chain.
	Receiver Receiver
	// Amount is what the receiver gets, in satoshis; it must be positive. The bridge output
	// holds Amount + BridgingFee + OperationFee.
	Amount       uint64
	BridgingFee  uint64
	OperationFee uint64
	// FeeRate is the Bitcoin fee rate in sat/vB. When zero the provider's estimate for
	// ConfTarget blocks is used.
	FeeRate provider.FeeRate
	// MaxFeeRate is the highest fee rate the transaction may use (given or estimated, after the
	// txbuilder.MinFeeRate floor), in sat/vB; provider.DefaultMaxFeeRate when zero.
	MaxFeeRate provider.FeeRate
	// ConfTarget is the target of the fee estimate in blocks; DefaultConfTarget when zero.
	ConfTarget int
	// AllowUnconfirmed lets the transaction spend unconfirmed outputs of the sender.
	AllowUnconfirmed bool
}

// CreateBridgingTx builds the unsigned deposit transaction for a user's wallet to sign.
//
// Inputs are UTXOs of the sender from the provider (confirmed ones, unless the request allows
// otherwise). Outputs are, in this order: the bridge address with V = Amount + BridgingFee +
// OperationFee (BridgeOutputIndex), the OP_RETURN with the SKY note (NoteOutputIndex), and the
// change to the sender when it is not dust. The Bitcoin fee comes on top of V and is the
// estimated size times the fee rate.
func CreateBridgingTx(ctx context.Context, p provider.ITxProvider, dto BridgingTxDto) (*Tx, error) {
	return createNoteTx(ctx, p, dto, TypeBridge)
}

// CreateFundTx is CreateBridgingTx for a fund note, which increases the hot wallet of the
// destination chain: the same transaction with the note type fund.
func CreateFundTx(ctx context.Context, p provider.ITxProvider, dto BridgingTxDto) (*Tx, error) {
	return createNoteTx(ctx, p, dto, TypeFund)
}

func createNoteTx(ctx context.Context, p provider.ITxProvider, dto BridgingTxDto, typ NoteType) (*Tx, error) {
	if dto.Amount == 0 {
		return nil, errors.New("amount must be positive")
	}

	note := &Note{
		Type:         typ,
		DestChainID:  dto.DstChainID,
		Receiver:     dto.Receiver,
		BridgingFee:  dto.BridgingFee,
		OperationFee: dto.OperationFee,
	}

	noteScript, err := NoteScript(note)
	if err != nil {
		return nil, err
	}

	if dto.Amount > math.MaxInt64 {
		return nil, errors.New("amount too large")
	}

	// note.fees() <= 2 * MaxFee and Amount is checked against MaxInt64, so the sum fits uint64
	total := dto.Amount + note.fees()
	if total > math.MaxInt64 {
		return nil, errors.New("amount and fees too large")
	}

	from, err := newSender(dto.Network, dto.SenderAddr, dto.SenderTaprootKey, dto.SenderRedeemScript)
	if err != nil {
		return nil, err
	}

	bridgeScript, err := wallet.PkScriptFromAddress(dto.BridgeAddr, dto.Network)
	if err != nil {
		return nil, fmt.Errorf("bridge address: %w", err)
	}

	outputs := []txbuilder.Output{
		{PkScript: bridgeScript, Value: int64(total)},
		{PkScript: noteScript, Value: 0},
	}

	return buildPSBT(ctx, p, from, outputs, feeParams{
		rate: dto.FeeRate, maxRate: dto.MaxFeeRate, confTarget: dto.ConfTarget, allowUnconfirmed: dto.AllowUnconfirmed,
	})
}
