package sendtx_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
)

var regtestParams = &chaincfg.RegressionNetParams

func seed(label string) []byte {
	h := sha256.Sum256([]byte("sendtx-test-" + label))

	return h[:]
}

// testAddr is a regtest address of the given kind with a key derived from the label.
func testAddr(t *testing.T, kind, label string) (string, []byte) {
	t.Helper()

	var (
		addr address.Address
		err  error
	)

	switch kind {
	case "p2wpkh":
		addr, err = address.NewAddressWitnessPubKeyHash(seed(label)[:20], regtestParams)
	case "p2tr":
		addr, err = address.NewAddressTaproot(seed(label), regtestParams)
	case "p2wsh":
		addr, err = address.NewAddressWitnessScriptHash(seed(label), regtestParams)
	case "p2pkh":
		addr, err = address.NewAddressPubKeyHash(seed(label)[:20], regtestParams)
	case "p2sh":
		addr, err = address.NewAddressScriptHashFromHash(seed(label)[:20], regtestParams)
	default:
		require.FailNow(t, "unknown address kind "+kind)
	}

	require.NoError(t, err)

	script, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)

	return addr.EncodeAddress(), script
}

// nestedAddr is a regtest P2SH-P2WPKH address with its P2SH script and redeem script.
func nestedAddr(t *testing.T, label string) (string, []byte, []byte) {
	t.Helper()

	redeem := append([]byte{txscript.OP_0, 20}, seed(label)[:20]...)

	addr, err := address.NewAddressScriptHash(redeem, regtestParams)
	require.NoError(t, err)

	script, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)

	return addr.EncodeAddress(), script, redeem
}

// taprootPair is a regtest key-path-only P2TR address with its script and x-only internal key.
func taprootPair(t *testing.T, label string) (string, []byte, []byte) {
	t.Helper()

	_, pubKey := btcec.PrivKeyFromBytes(seed(label))
	internal := schnorr.SerializePubKey(pubKey)

	pub, err := btcec.ParsePubKey(append([]byte{0x02}, internal...))
	require.NoError(t, err)

	addr, err := address.NewAddressTaproot(schnorr.SerializePubKey(txscript.ComputeTaprootKeyNoScript(pub)), regtestParams)
	require.NoError(t, err)

	script, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)

	return addr.EncodeAddress(), script, internal
}

func outPoint(n int, index uint32) wire.OutPoint {
	return wire.OutPoint{Hash: chainhash.HashH([]byte(fmt.Sprintf("tx-%d", n))), Index: index}
}

func confirmed(n int, value int64) provider.Utxo {
	return provider.Utxo{OutPoint: outPoint(n, 0), Value: value, Confirmed: true, BlockHeight: 100}
}

// fakeProvider is an ITxProvider with canned answers; unused methods panic.
type fakeProvider struct {
	provider.ITxProvider

	utxos      []provider.Utxo
	utxosErr   error
	feeRate    provider.FeeRate
	feeErr     error
	confTarget int
	txs        map[chainhash.Hash]*wire.MsgTx
	utxoAddr   string
}

// setUTXOs replaces the provider's UTXOs with confirmed outputs of the values paying script, each
// created by a previous transaction the provider also serves.
func (f *fakeProvider) setUTXOs(script []byte, values ...int64) {
	f.utxos, f.txs = nil, map[chainhash.Hash]*wire.MsgTx{}

	for i, v := range values {
		prev := wire.NewMsgTx(2)
		prev.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.HashH([]byte{byte(i)}), Index: uint32(i)}, nil, nil))
		prev.AddTxOut(wire.NewTxOut(v, script))
		f.txs[prev.TxHash()] = prev
		f.utxos = append(f.utxos, provider.Utxo{
			OutPoint: wire.OutPoint{Hash: prev.TxHash()}, Value: v, Confirmed: true, BlockHeight: 100,
		})
	}
}

func (f *fakeProvider) GetUtxos(_ context.Context, addr string) ([]provider.Utxo, error) {
	f.utxoAddr = addr

	return f.utxos, f.utxosErr
}

func (f *fakeProvider) EstimateFeeRate(_ context.Context, confTarget int) (provider.FeeRate, error) {
	f.confTarget = confTarget

	return f.feeRate, f.feeErr
}

func (f *fakeProvider) GetTx(_ context.Context, txid chainhash.Hash) (*wire.MsgTx, error) {
	if tx, ok := f.txs[txid]; ok {
		return tx, nil
	}

	return nil, provider.ErrNotFound
}
