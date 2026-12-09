package indexer

import (
	"fmt"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
)

// witnessScaleFactor is the weight of a byte outside the witness (BIP141).
const witnessScaleFactor = 4

// NewTxs converts the transactions of a block, in block order. A transaction whose prevouts are
// missing or do not match its inputs makes it fail with provider.ErrPrevoutsUnavailable, so a
// block is never indexed with guessed inputs.
func NewTxs(block *provider.Block, params *chaincfg.Params) ([]*Tx, error) {
	txs := make([]*Tx, 0, len(block.Txs))

	for i := range block.Txs {
		tx, err := newTx(&block.Txs[i], block, uint32(i), params)
		if err != nil {
			return nil, fmt.Errorf("block %s: tx %d: %w", block.Hash, i, err)
		}

		txs = append(txs, tx)
	}

	return txs, nil
}

func newTx(btx *provider.BlockTx, block *provider.Block, index uint32, params *chaincfg.Params) (*Tx, error) {
	msg := btx.Tx

	tx := &Tx{
		TxID:      btx.Txid,
		Height:    block.Height,
		BlockHash: block.Hash,
		Index:     index,
		Coinbase:  btx.Coinbase,
		Inputs:    make([]TxInput, len(msg.TxIn)),
		Outputs:   make([]TxOutput, len(msg.TxOut)),
		Fee:       btx.Fee,
		VSize:     vsize(msg),
	}

	if !btx.Coinbase && len(btx.Prevouts) != len(msg.TxIn) {
		return nil, fmt.Errorf("%w: %d prevouts for %d inputs", provider.ErrPrevoutsUnavailable,
			len(btx.Prevouts), len(msg.TxIn))
	}

	for i, in := range msg.TxIn {
		tx.Inputs[i] = TxInput{
			TxID:     in.PreviousOutPoint.Hash,
			Vout:     in.PreviousOutPoint.Index,
			Sequence: in.Sequence,
		}

		if btx.Coinbase {
			continue
		}

		prevout := btx.Prevouts[i]
		if prevout == nil {
			return nil, fmt.Errorf("input %d: %w", i, provider.ErrPrevoutsUnavailable)
		}

		tx.Inputs[i].Prevout = newTxOutput(prevout, params)
	}

	for i, out := range msg.TxOut {
		tx.Outputs[i] = *newTxOutput(out, params)

		if len(out.PkScript) > 0 && out.PkScript[0] == txscript.OP_RETURN {
			tx.OpReturns = append(tx.OpReturns, OpReturn{
				Vout: uint32(i),
				Data: opReturnData(out.PkScript),
			})
		}
	}

	return tx, nil
}

func newTxOutput(out *wire.TxOut, params *chaincfg.Params) *TxOutput {
	return &TxOutput{
		Value:    out.Value,
		PkScript: HexBytes(out.PkScript),
		Address:  addressOf(out.PkScript, params),
	}
}

// addressOf returns the address of the standard script types that have one.
func addressOf(pkScript []byte, params *chaincfg.Params) string {
	class, addrs, _, err := txscript.ExtractPkScriptAddrs(pkScript, params)
	if err != nil || len(addrs) != 1 {
		return ""
	}

	switch class {
	case txscript.PubKeyHashTy, txscript.ScriptHashTy, txscript.WitnessV0PubKeyHashTy,
		txscript.WitnessV0ScriptHashTy, txscript.WitnessV1TaprootTy:
		return addrs[0].EncodeAddress()
	default:
		return ""
	}
}

// opReturnData concatenates the data pushes of an OP_RETURN script. It returns nil for a script
// that does not parse.
func opReturnData(pkScript []byte) HexBytes {
	pushes, err := txscript.PushedData(pkScript[1:])
	if err != nil {
		return nil
	}

	var data HexBytes

	for _, push := range pushes {
		data = append(data, push...)
	}

	return data
}

// vsize is the virtual size of the transaction: its weight divided by 4, rounded up.
func vsize(tx *wire.MsgTx) int64 {
	weight := int64(tx.SerializeSizeStripped())*(witnessScaleFactor-1) + int64(tx.SerializeSize())

	return (weight + witnessScaleFactor - 1) / witnessScaleFactor
}
