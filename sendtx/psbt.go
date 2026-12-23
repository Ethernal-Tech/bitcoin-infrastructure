package sendtx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
)

const (
	// DefaultConfTarget is the number of blocks the fee estimate aims at when a request does
	// not give one.
	DefaultConfTarget = 6

	// txVersion is the version of the transactions built here.
	txVersion = 2
	// rbfSequence signals replaceability (BIP125) without disabling the locktime, so the
	// user's wallet can fee-bump a deposit that is stuck.
	rbfSequence = wire.MaxTxInSequenceNum - 2

	taprootKeyLen = 32
)

// Tx is an unsigned transaction as a PSBT, ready for a wallet to sign.
type Tx struct {
	// Packet is the PSBT. Every input carries its UTXO (witness or full previous transaction),
	// so a wallet can show the fee.
	Packet *psbt.Packet
	// Fee is what the transaction pays in satoshis. It already includes dust change given up.
	Fee int64
	// FeeRate is the rate in sat/vB the fee was computed from.
	FeeRate provider.FeeRate
	// VSize is the estimated virtual size of the signed transaction.
	VSize int
	// ChangeIndex is the index of the change output, or -1 when there is none.
	ChangeIndex int
}

// Base64 returns the PSBT in the base64 form wallets take.
func (t *Tx) Base64() (string, error) {
	return t.Packet.B64Encode()
}

// sender is the address that pays a transaction.
type sender struct {
	addr   string
	script []byte
	// tapKey is the optional x-only internal key of a P2TR sender, added to the PSBT inputs
	// because some wallets need it to find the key.
	tapKey []byte
	// redeem is the redeem script of a P2SH sender (P2SH-P2WPKH), put in the PSBT inputs.
	redeem []byte
}

func newSender(network common.Network, addr string, tapKey, redeem []byte) (*sender, error) {
	script, err := wallet.PkScriptFromAddress(addr, network)
	if err != nil {
		return nil, fmt.Errorf("sender: %w", err)
	}

	switch {
	case txscript.IsPayToScriptHash(script):
		// Only P2SH-P2WPKH is sized and supported; the redeem script proves it is that.
		if len(redeem) == 0 {
			return nil, errors.New("sender: a P2SH sender needs its redeem script")
		}

		if !bytes.Equal(address.Hash160(redeem), script[2:22]) {
			return nil, errors.New("sender: the redeem script does not match the P2SH address")
		}

		if !txscript.IsPayToWitnessPubKeyHash(redeem) {
			return nil, errors.New("sender: only P2SH-P2WPKH senders are supported (redeem script is not P2WPKH)")
		}
	case len(redeem) != 0:
		return nil, errors.New("sender: a redeem script is only for a P2SH sender")
	}

	if len(tapKey) != 0 {
		if err := checkTaprootKey(script, tapKey); err != nil {
			return nil, err
		}
	}

	return &sender{addr: addr, script: script, tapKey: tapKey, redeem: redeem}, nil
}

// checkTaprootKey checks that the address is the key-path-only P2TR address of the internal key
// (the output key is the internal key tweaked with no script tree).
func checkTaprootKey(script, tapKey []byte) error {
	if !txscript.IsPayToTaproot(script) || len(tapKey) != taprootKeyLen {
		return errors.New("sender: taproot internal key must be 32 bytes and the sender a P2TR address")
	}

	internal, err := btcec.ParsePubKey(append([]byte{0x02}, tapKey...))
	if err != nil {
		return fmt.Errorf("sender: taproot internal key: %w", err)
	}

	outputKey := schnorr.SerializePubKey(txscript.ComputeTaprootKeyNoScript(internal))
	if !bytes.Equal(outputKey, script[2:]) {
		return errors.New("sender: taproot internal key does not match the sender address")
	}

	return nil
}

// feeParams are the fee settings of a request.
type feeParams struct {
	rate             provider.FeeRate
	maxRate          provider.FeeRate
	confTarget       int
	allowUnconfirmed bool
}

// utxoSet are the UTXOs of the sender a transaction is built from: the required ones are always spent.
type utxoSet struct {
	required, others []provider.Utxo
}

// listUtxos returns the UTXOs of the sender without the excluded ones.
func listUtxos(
	ctx context.Context, p provider.ITxProvider, from *sender, excluded []wire.OutPoint,
) ([]provider.Utxo, error) {
	utxos, err := p.GetUtxos(ctx, from.addr)
	if err != nil {
		return nil, fmt.Errorf("get UTXOs of %s: %w", from.addr, err)
	}

	return without(utxos, excluded), nil
}

func without(utxos []provider.Utxo, excluded []wire.OutPoint) []provider.Utxo {
	skip := make(map[wire.OutPoint]struct{}, len(excluded))
	for _, op := range excluded {
		skip[op] = struct{}{}
	}

	return slices.DeleteFunc(slices.Clone(utxos), func(u provider.Utxo) bool {
		_, found := skip[u.OutPoint]

		return found
	})
}

// buildPSBT chooses inputs from the UTXOs of the sender for the outputs, and returns the PSBT.
func buildPSBT(
	ctx context.Context, p provider.ITxProvider, from *sender, outputs []txbuilder.Output, utxos utxoSet, fp feeParams,
) (*Tx, error) {
	rate := fp.rate

	if rate == 0 {
		target := fp.confTarget
		if target == 0 {
			target = DefaultConfTarget
		}

		var err error
		if rate, err = p.EstimateFeeRate(ctx, target); err != nil {
			return nil, fmt.Errorf("estimate fee rate: %w", err)
		}
	}

	inputs := func(utxos []provider.Utxo) []txbuilder.Input {
		result := make([]txbuilder.Input, len(utxos))
		for i, u := range utxos {
			result[i] = txbuilder.Input{Utxo: u, PkScript: from.script}
		}

		return result
	}

	plan, err := txbuilder.Build(txbuilder.Params{
		Required:         inputs(utxos.required),
		Candidates:       inputs(utxos.others),
		AllowUnconfirmed: fp.allowUnconfirmed,
		Outputs:          outputs,
		ChangeScript:     from.script,
		FeeRate:          rate,
		MaxFeeRate:       fp.maxRate,
	})
	if err != nil {
		return nil, err
	}

	packet, err := newPacket(ctx, p, from, plan)
	if err != nil {
		return nil, err
	}

	return &Tx{
		Packet:      packet,
		Fee:         plan.Fee,
		FeeRate:     max(rate, txbuilder.MinFeeRate),
		VSize:       plan.VSize,
		ChangeIndex: plan.ChangeIndex,
	}, nil
}

// newPacket turns a plan into a PSBT with the UTXO data of every input.
func newPacket(
	ctx context.Context, p provider.ITxProvider, from *sender, plan *txbuilder.Result,
) (*psbt.Packet, error) {
	outPoints := make([]*wire.OutPoint, len(plan.Inputs))
	sequences := make([]uint32, len(plan.Inputs))

	for i := range plan.Inputs {
		op := plan.Inputs[i].Utxo.OutPoint
		outPoints[i] = &op
		sequences[i] = rbfSequence
	}

	txOuts := make([]*wire.TxOut, len(plan.Outputs))
	for i, o := range plan.Outputs {
		txOuts[i] = wire.NewTxOut(o.Value, o.PkScript)
	}

	packet, err := psbt.New(outPoints, txOuts, txVersion, 0, sequences)
	if err != nil {
		return nil, fmt.Errorf("create PSBT: %w", err)
	}

	updater, err := psbt.NewUpdater(packet)
	if err != nil {
		return nil, fmt.Errorf("create PSBT updater: %w", err)
	}

	// The signer must be able to check the amount it signs for: segwit inputs carry the witness
	// UTXO and, except for Taproot, the whole previous transaction as well, since a signature of
	// a segwit v0 input does not commit to the amount of other inputs and a lying UTXO could make
	// a wallet pay a hidden fee. All inputs share the sender's script, so one kind applies.
	isP2TR := txscript.IsPayToTaproot(from.script)
	needFullTx := !isP2TR
	needWitness := !txscript.IsPayToPubKeyHash(from.script)
	prevTxs := make(map[chainhash.Hash]*wire.MsgTx)

	for i, in := range plan.Inputs {
		if needFullTx {
			prev, err := fetchPrevTx(ctx, p, prevTxs, in)
			if err != nil {
				return nil, fmt.Errorf("input %d: %w", i, err)
			}

			if err := updater.AddInNonWitnessUtxo(prev, i); err != nil {
				return nil, fmt.Errorf("input %d: previous transaction: %w", i, err)
			}
		}

		if needWitness {
			if err := updater.AddInWitnessUtxo(wire.NewTxOut(in.Utxo.Value, in.PkScript), i); err != nil {
				return nil, fmt.Errorf("input %d: witness UTXO: %w", i, err)
			}
		}

		packet.Inputs[i].TaprootInternalKey = bytes.Clone(from.tapKey)
		packet.Inputs[i].RedeemScript = bytes.Clone(from.redeem)
	}

	return packet, nil
}

// fetchPrevTx gets the transaction an input spends and checks that it is the one the provider
// named: the txid, the output index, the value and the script must all match.
func fetchPrevTx(
	ctx context.Context, p provider.ITxProvider, cache map[chainhash.Hash]*wire.MsgTx, in txbuilder.Input,
) (*wire.MsgTx, error) {
	op := in.Utxo.OutPoint

	prev, ok := cache[op.Hash]
	if !ok {
		var err error
		if prev, err = p.GetTx(ctx, op.Hash); err != nil {
			return nil, fmt.Errorf("get transaction %s: %w", op.Hash, err)
		}

		if prev.TxHash() != op.Hash {
			return nil, fmt.Errorf("provider returned a different transaction for %s", op.Hash)
		}

		cache[op.Hash] = prev
	}

	if int(op.Index) >= len(prev.TxOut) {
		return nil, fmt.Errorf("transaction %s has no output %d", op.Hash, op.Index)
	}

	out := prev.TxOut[op.Index]
	if out.Value != in.Utxo.Value || !bytes.Equal(out.PkScript, in.PkScript) {
		return nil, fmt.Errorf("output %s does not match the UTXO the provider listed", op)
	}

	return prev, nil
}
