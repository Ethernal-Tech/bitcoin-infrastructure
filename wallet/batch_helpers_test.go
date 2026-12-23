package wallet

import (
	"crypto/sha256"
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// batchFixture is a batch with the wallets of its n validators.
type batchFixture struct {
	batch   *Batch
	wallets []*Wallet
}

// newBatchFixture builds a batch of n validators with bridgeIn bridging inputs, feeIn fee inputs
// and, when withCancel, a cancel_b over the fee inputs. Keys and outpoints are deterministic.
// The inputs alternate bridging and fee as far as both last, so the groups interleave.
func newBatchFixture(tb testing.TB, n, bridgeIn, feeIn int, withCancel bool) *batchFixture {
	tb.Helper()

	f := buildBatchFixture(tb, n, bridgeIn, feeIn, withCancel)
	require.NoError(tb, f.batch.Validate())

	return f
}

// buildBatchFixture is newBatchFixture without the final validation.
func buildBatchFixture(tb testing.TB, n, bridgeIn, feeIn int, withCancel bool) *batchFixture {
	tb.Helper()

	wallets := make([]*Wallet, n)
	payment := make([]XOnlyPubKey, n)
	fee := make([]XOnlyPubKey, n)

	for i := range wallets {
		m := sha256.Sum256([]byte(fmt.Sprintf("batch-test/%d/%d/payment", n, i)))
		f := sha256.Sum256([]byte(fmt.Sprintf("batch-test/%d/%d/fee", n, i)))

		w, err := NewWallet(m[:], f[:])
		require.NoError(tb, err)

		wallets[i], payment[i], fee[i] = w, w.MultiSig.PublicKey(), w.Fee.PublicKey()
	}

	bridgeScript, err := NewBridgeMultiATaprootScript(payment)
	require.NoError(tb, err)

	feeScript, err := NewBridgeMultiATaprootScript(fee)
	require.NoError(tb, err)

	batch := &Batch{Tx: wire.NewMsgTx(BatchTxVersion), Bridge: bridgeScript, Fee: feeScript}

	for bi, fi := 0, 0; bi < bridgeIn || fi < feeIn; {
		group := GroupBridging
		if bi >= bridgeIn || (fi < feeIn && (bi+fi)%2 == 1) {
			group = GroupFee
		}

		var label string

		if group == GroupFee {
			label, fi = fmt.Sprintf("fee/%d", fi), fi+1
		} else {
			label, bi = fmt.Sprintf("bridge/%d", bi), bi+1
		}

		hash := chainhash.Hash(sha256.Sum256([]byte("utxo/" + label)))
		in := wire.NewTxIn(wire.NewOutPoint(&hash, uint32(len(batch.Tx.TxIn))), nil, nil)
		in.Sequence = 0xfffffffd

		batch.Tx.AddTxIn(in)
		batch.Amounts = append(batch.Amounts, 100_000+int64(len(batch.Amounts))*1_000)
		batch.Groups = append(batch.Groups, group)
	}

	batch.Tx.AddTxOut(wire.NewTxOut(50_000, P2TRPkScript(bridgeScript.OutputKey())))
	batch.Tx.AddTxOut(wire.NewTxOut(0, []byte{txscript.OP_RETURN, 0x02, 'h', 'i'}))
	batch.Tx.LockTime = 880_000

	if withCancel {
		batch.Cancel = wire.NewMsgTx(BatchTxVersion)

		for _, i := range batch.feeInputIndexes() {
			in := wire.NewTxIn(&batch.Tx.TxIn[i].PreviousOutPoint, nil, nil)
			in.Sequence = 0xfffffffd

			batch.Cancel.AddTxIn(in)
		}

		batch.Cancel.AddTxOut(wire.NewTxOut(40_000, P2TRPkScript(feeScript.OutputKey())))
		batch.Cancel.LockTime = 880_006
	}

	return &batchFixture{batch: batch, wallets: wallets}
}

// witnesses signs the batch with the wallets at the given positions and returns the payment
// and fee witnesses of each, payment first.
func (f *batchFixture) witnesses(t *testing.T, positions []int) []*BitcoinKeyWitness {
	t.Helper()

	out := make([]*BitcoinKeyWitness, 0, 2*len(positions))

	for _, p := range positions {
		payment, fee, err := CreateTxWitness(f.batch, f.wallets[p])
		require.NoError(t, err)

		out = append(out, payment, fee)
	}

	return out
}

// split returns the payment witnesses of the first positions and the fee witnesses of the second.
func (f *batchFixture) split(t *testing.T, paymentBy, feeBy []int) []*BitcoinKeyWitness {
	t.Helper()

	out := make([]*BitcoinKeyWitness, 0, len(paymentBy)+len(feeBy))

	for _, p := range paymentBy {
		payment, _, err := CreateTxWitness(f.batch, f.wallets[p])
		require.NoError(t, err)

		out = append(out, payment)
	}

	for _, p := range feeBy {
		_, fee, err := CreateTxWitness(f.batch, f.wallets[p])
		require.NoError(t, err)

		out = append(out, fee)
	}

	return out
}

// randomSubset returns count distinct positions out of n in random order.
func randomSubset(rng *rand.Rand, n, count int) []int {
	return rng.Perm(n)[:count]
}

func shuffled[T any](rng *rand.Rand, in []T) []T {
	out := append([]T(nil), in...)
	rng.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })

	return out
}

// requireScriptsValid runs the script interpreter over every input of signed. amounts and
// scripts describe the spent outputs, per input of signed.
func requireScriptsValid(t *testing.T, signed *wire.MsgTx, amounts []int64, pkScripts [][]byte) {
	t.Helper()

	prevouts := make(map[wire.OutPoint]*wire.TxOut, len(signed.TxIn))
	for i, in := range signed.TxIn {
		prevouts[in.PreviousOutPoint] = wire.NewTxOut(amounts[i], pkScripts[i])
	}

	fetcher := txscript.NewMultiPrevOutFetcher(prevouts)
	hashes := txscript.NewTxSigHashes(signed, fetcher)

	for i := range signed.TxIn {
		vm, err := txscript.NewEngine(pkScripts[i], signed, i, txscript.StandardVerifyFlags,
			nil, hashes, amounts[i], fetcher)
		require.NoError(t, err, "input %d", i)
		require.NoError(t, vm.Execute(), "input %d", i)
	}
}

// requireBatchValid runs the interpreter over b, and over cancel_b when it is given.
func requireBatchValid(t *testing.T, batch *Batch, b, cancel *wire.MsgTx) {
	t.Helper()

	scripts := make([][]byte, len(batch.Groups))
	for i, g := range batch.Groups {
		scripts[i] = batch.scriptOf(g).pkScript
	}

	requireScriptsValid(t, b, batch.Amounts, scripts)

	if cancel == nil {
		return
	}

	var amounts []int64

	var feeScripts [][]byte

	for _, i := range batch.feeInputIndexes() {
		amounts = append(amounts, batch.Amounts[i])
		feeScripts = append(feeScripts, batch.Fee.pkScript)
	}

	requireScriptsValid(t, cancel, amounts, feeScripts)
}

// signatureCount is the number of non-empty items of a multi_a witness stack.
func signatureCount(stack [][]byte) int {
	n := 0

	for _, item := range stack[:len(stack)-2] {
		if len(item) > 0 {
			n++
		}
	}

	return n
}
