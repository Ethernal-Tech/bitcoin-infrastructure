package txbuilder_test

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
)

// labelKey is the 32-byte private key sha256(label), the derivation of the batch record test
// vectors.
func labelKey(label string) []byte {
	h := sha256.Sum256([]byte(label))

	return h[:]
}

// testValidators returns n wallets and the bridging and fee scripts over their keys (quorum
// floor(2n/3)+1).
func testValidators(
	t *testing.T, n int,
) (wallets []*wallet.Wallet, bridge, fee *wallet.MultiATaprootScript) {
	t.Helper()

	bridgeKeys := make([]wallet.XOnlyPubKey, 0, n)
	feeKeys := make([]wallet.XOnlyPubKey, 0, n)

	for i := range n {
		w, err := wallet.NewWallet(
			labelKey(fmt.Sprintf("txbuilder-test/n%d/payment/%d", n, i)),
			labelKey(fmt.Sprintf("txbuilder-test/n%d/fee/%d", n, i)))
		require.NoError(t, err)

		wallets = append(wallets, w)
		bridgeKeys = append(bridgeKeys, w.MultiSig.PublicKey())
		feeKeys = append(feeKeys, w.Fee.PublicKey())
	}

	var err error

	bridge, err = wallet.NewBridgeMultiATaprootScript(bridgeKeys)
	require.NoError(t, err)

	fee, err = wallet.NewBridgeMultiATaprootScript(feeKeys)
	require.NoError(t, err)

	return wallets, bridge, fee
}

// testUtxo is a confirmed UTXO whose txid derives from a label.
func testUtxo(label string, index uint32, value int64) provider.Utxo {
	return provider.Utxo{
		OutPoint:  wire.OutPoint{Hash: chainhash.Hash(sha256.Sum256([]byte(label))), Index: index},
		Value:     value,
		Confirmed: true,
	}
}

// testUtxos returns count UTXOs "<prefix>/<i>" of the given value.
func testUtxos(prefix string, count int, value int64) []provider.Utxo {
	out := make([]provider.Utxo, count)
	for i := range out {
		out[i] = testUtxo(fmt.Sprintf("%s/%d", prefix, i), 0, value)
	}

	return out
}

// p2wsh and p2sh complete the script helpers of builder_test.go.
func p2wsh(b byte) []byte {
	return append([]byte{0x00, 32}, bytes.Repeat([]byte{b}, 32)...)
}

func p2sh(b byte) []byte {
	s := []byte{0xa9, 20}
	for range 20 {
		s = append(s, b)
	}

	return append(s, 0x87)
}

// testMaxFee is a cap on a boost fee that no test reaches.
const testMaxFee = 1_000_000_000

// payoutParams is a small valid batch: 3 bridging UTXOs, one fee UTXO, two receivers.
func payoutParams(t *testing.T) txbuilder.BatchParams {
	t.Helper()

	_, bridge, fee := testValidators(t, 4)

	return txbuilder.BatchParams{
		BatchID:       7,
		Height:        880_000,
		SigningHeight: 880_002,
		BaseFeeRate:   2_000,
		Receivers: []txbuilder.Receiver{
			{PkScript: p2tr(0xbb), Amount: 60_000},
			{PkScript: p2wpkh(0xaa), Amount: 15_000},
		},
		FeeReceivers:  []int64{1_000, 1_000},
		BridgingUtxos: testUtxos("bridge", 3, 40_000),
		FeeUtxos:      testUtxos("fee", 1, 1_000_000),
		Bridge:        bridge,
		Fee:           fee,
	}
}

// shuffled returns a copy of in in an order the seed picks.
func shuffled[T any](seed uint64, in []T) []T {
	out := append([]T(nil), in...)
	rng := rand.New(rand.NewPCG(seed, seed+1))
	rng.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })

	return out
}

// mustBuild builds a batch and requires success.
func mustBuild(t *testing.T, p txbuilder.BatchParams) *wallet.Batch {
	t.Helper()

	batch, err := txbuilder.BuildBatch(p)
	require.NoError(t, err)
	require.NoError(t, batch.Validate())

	return batch
}

// keyOf is the x-only public key of the private key sha256(label), the label being formatted.
func keyOf(t *testing.T, format string, args ...any) wallet.XOnlyPubKey {
	t.Helper()

	key, err := wallet.NewKey(labelKey(fmt.Sprintf(format, args...)))
	require.NoError(t, err)

	return key.PublicKey()
}

// referenceUtxo is a UTXO of the reference vectors: its txid, as hex, is sha256(prefix+j), so
// the hash bytes are the digest reversed.
func referenceUtxo(t *testing.T, prefix string, j int, vout uint32, value int64) provider.Utxo {
	t.Helper()

	digest := sha256.Sum256([]byte(fmt.Sprintf("%s%d", prefix, j)))
	slices.Reverse(digest[:])

	return provider.Utxo{
		OutPoint:  wire.OutPoint{Hash: chainhash.Hash(digest), Index: vout},
		Value:     value,
		Confirmed: true,
	}
}

func encoded(t *testing.T, b *wallet.Batch) []byte {
	t.Helper()

	record, err := wallet.EncodeBatch(b)
	require.NoError(t, err)

	return record
}
