package wallet

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// testKey derives the deterministic key i that the golden addresses were computed from.
func testKey(t *testing.T, i int) *Key {
	t.Helper()

	h := sha256.Sum256([]byte(fmt.Sprintf("wallet-test-key-%d", i)))

	key, err := NewKey(h[:])
	require.NoError(t, err)

	return key
}

func testKeys(t *testing.T, n int) []*Key {
	t.Helper()

	keys := make([]*Key, n)
	for i := range keys {
		keys[i] = testKey(t, i)
	}

	return keys
}

func pubKeys(keys []*Key) []XOnlyPubKey {
	out := make([]XOnlyPubKey, len(keys))
	for i, k := range keys {
		out[i] = k.PublicKey()
	}

	return out
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()

	b, err := hex.DecodeString(s)
	require.NoError(t, err)

	return b
}

// spendTx builds a one-input, one-output transaction spending an output of the given amount
// and script, and returns it with the matching prevouts.
func spendTx(pkScript []byte, amount int64) (*wire.MsgTx, []*wire.TxOut) {
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&chainhash.Hash{1, 2, 3}, 1), nil, nil))
	tx.AddTxOut(wire.NewTxOut(amount-1000, []byte{0x51, 0x20, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9}))

	return tx, []*wire.TxOut{wire.NewTxOut(amount, pkScript)}
}

func hexOf(b []byte) string {
	return hex.EncodeToString(b)
}

// tapLeafHash is the BIP341 TapLeaf hash of a script with the given leaf version.
func tapLeafHash(leafVersion byte, script []byte) [32]byte {
	return txscript.NewTapLeaf(txscript.TapscriptLeafVersion(leafVersion), script).TapHash()
}

// keyPathSigHash is the BIP341 key-path digest for any hash type, computed by btcd; the
// wallet itself only builds script-path SIGHASH_DEFAULT digests.
func keyPathSigHash(tx *wire.MsgTx, prevouts []*wire.TxOut, idx int, hashType txscript.SigHashType) ([32]byte, error) {
	fetched := make(map[wire.OutPoint]*wire.TxOut, len(prevouts))
	for i, in := range tx.TxIn {
		fetched[in.PreviousOutPoint] = prevouts[i]
	}

	fetcher := txscript.NewMultiPrevOutFetcher(fetched)

	var out [32]byte

	digest, err := txscript.CalcTaprootSignatureHash(txscript.NewTxSigHashes(tx, fetcher), hashType, tx, idx, fetcher)
	copy(out[:], digest)

	return out, err
}
