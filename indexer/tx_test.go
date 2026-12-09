package indexer_test

import (
	"testing"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
)

func TestNewTxs_ModelsTransactions(t *testing.T) {
	t.Parallel()

	addr, script := testAddress(t, 7)

	opReturn, err := txscript.NewScriptBuilder().AddOp(txscript.OP_RETURN).AddData([]byte("SKY")).
		AddData([]byte{1, 2, 3}).Script()
	require.NoError(t, err)

	in := freshCoin(100_000)
	btx, _ := payTx(t, []coin{in}, wire.NewTxOut(60_000, script), wire.NewTxOut(0, opReturn),
		wire.NewTxOut(30_000, []byte{txscript.OP_TRUE}))

	// A segwit transaction: vsize is weight/4 rounded up, below the serialized size.
	weight := int64(btx.Tx.SerializeSizeStripped())*3 + int64(btx.Tx.SerializeSize())
	require.Less(t, int64(btx.Tx.SerializeSizeStripped()), int64(btx.Tx.SerializeSize()))

	coinbase := wire.NewMsgTx(2)
	coinbase.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&indexer.Hash{}, wire.MaxPrevOutIndex), []byte{1}, nil))
	coinbase.AddTxOut(wire.NewTxOut(5_000_000_000, script))

	block := &provider.Block{
		BlockHeader: provider.BlockHeader{Hash: indexer.Hash{5}, Height: 77},
		Txs: []provider.BlockTx{
			{Tx: coinbase, Txid: coinbase.TxHash(), Coinbase: true},
			btx,
		},
	}

	txs, err := indexer.NewTxs(block, &chaincfg.RegressionNetParams)
	require.NoError(t, err)
	require.Len(t, txs, 2)

	cb := txs[0]
	require.True(t, cb.Coinbase)
	require.Nil(t, cb.Inputs[0].Prevout)
	require.Zero(t, cb.Fee)
	require.Equal(t, addr, cb.Outputs[0].Address)

	tx := txs[1]
	require.Equal(t, btx.Txid, tx.TxID)
	require.EqualValues(t, 77, tx.Height)
	require.Equal(t, indexer.Hash{5}, tx.BlockHash)
	require.EqualValues(t, 1, tx.Index)
	require.EqualValues(t, 10_000, tx.Fee)
	require.Equal(t, (weight+3)/4, tx.VSize)

	require.Equal(t, in.outpoint.Hash, tx.Inputs[0].TxID)
	require.EqualValues(t, 100_000, tx.Inputs[0].Prevout.Value)

	require.Equal(t, addr, tx.Outputs[0].Address)
	require.Equal(t, indexer.HexBytes(script), tx.Outputs[0].PkScript)
	require.Empty(t, tx.Outputs[1].Address, "OP_RETURN has no address")
	require.Empty(t, tx.Outputs[2].Address, "non-standard script has no address")

	require.Equal(t, []indexer.OpReturn{{Vout: 1, Data: []byte("SKY\x01\x02\x03")}}, tx.OpReturns)
}

func TestNewTxs_FailsClosedWithoutPrevouts(t *testing.T) {
	t.Parallel()

	_, script := testAddress(t, 7)
	in := freshCoin(10_000)

	for name, mutate := range map[string]func(*provider.BlockTx){
		"no prevouts":      func(b *provider.BlockTx) { b.Prevouts = nil },
		"missing one":      func(b *provider.BlockTx) { b.Prevouts = []*wire.TxOut{nil} },
		"count mismatches": func(b *provider.BlockTx) { b.Prevouts = append(b.Prevouts, b.Prevouts[0]) },
	} {
		btx, _ := payTx(t, []coin{in}, wire.NewTxOut(5_000, script))
		mutate(&btx)

		block := &provider.Block{Txs: []provider.BlockTx{{Tx: wire.NewMsgTx(2), Coinbase: true}, btx}}

		_, err := indexer.NewTxs(block, &chaincfg.RegressionNetParams)
		require.ErrorIs(t, err, provider.ErrPrevoutsUnavailable, name)
	}
}

func TestHexBytes_JSON(t *testing.T) {
	t.Parallel()

	var h indexer.HexBytes

	require.NoError(t, h.UnmarshalText([]byte("00ff")))
	require.Equal(t, indexer.HexBytes{0, 0xff}, h)
	require.Error(t, h.UnmarshalText([]byte("zz")))
}
