package wallet

import (
	"math/rand/v2"
	"testing"

	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// One validator that signed twice (fresh aux_rand gives different valid signatures) must not
// make the assembled transaction depend on which witness arrives first.
func TestAssembleIsIndependentOfOrderWhenAKeySignedTwice(t *testing.T) {
	t.Parallel()

	f := newBatchFixture(t, 7, 3, 2, true)
	rng := rand.New(rand.NewPCG(21, 22))

	first := f.witnesses(t, []int{0, 1, 2, 3, 4})
	second := f.witnesses(t, []int{0, 1, 2, 3, 4}) // the same validators, other signatures

	for i := range first {
		require.NotEqual(t, first[i].Signatures[0].Signature, second[i].Signatures[0].Signature)
	}

	all := append(append([]*BitcoinKeyWitness{}, first...), second...)

	want, err := AssembleTxWitnesses(f.batch, all)
	require.NoError(t, err)

	wantCancel, err := AssembleCancelWitnesses(f.batch, all)
	require.NoError(t, err)

	for range 50 {
		shuffledAll := shuffled(rng, all)

		got, err := AssembleTxWitnesses(f.batch, shuffledAll)
		require.NoError(t, err)
		require.Equal(t, want, got)

		gotCancel, err := AssembleCancelWitnesses(f.batch, shuffledAll)
		require.NoError(t, err)
		require.Equal(t, wantCancel, gotCancel)
	}

	requireBatchValid(t, f.batch, want, wantCancel)
}

func TestValidateRejectsGroupsThatCannotBeSignedInOneWitness(t *testing.T) {
	t.Parallel()

	// 41 fee inputs and their 41 cancel_b inputs: 82 entries in the fee witness
	f := buildBatchFixture(t, 4, 1, 41, true)
	require.ErrorIs(t, f.batch.Validate(), ErrInvalidBatch)

	_, err := EncodeBatch(f.batch)
	require.ErrorIs(t, err, ErrInvalidBatch)

	_, _, err = CreateTxWitness(f.batch, f.wallets[0])
	require.ErrorIs(t, err, ErrInvalidBatch)

	// 81 bridging inputs
	g := buildBatchFixture(t, 4, 81, 1, true)
	require.ErrorIs(t, g.batch.Validate(), ErrInvalidBatch)

	// the limits themselves are fine: 80 bridging, 40 fee + 40 cancel
	ok := newBatchFixture(t, 4, 80, 40, true)
	require.NoError(t, ok.batch.Validate())

	payment, fee, err := CreateTxWitness(ok.batch, ok.wallets[0])
	require.NoError(t, err)
	require.Len(t, payment.Signatures, MaxWitnessSignatures)
	require.Len(t, fee.Signatures, MaxWitnessSignatures)

	record, err := EncodeBatch(ok.batch)
	require.NoError(t, err)

	raw, err := fee.Encode()
	require.NoError(t, err)
	require.NoError(t, VerifyBatchWitness(record, raw, fee.PubKey))
}

func TestBatchTxHashOfZeroBatchDoesNotPanic(t *testing.T) {
	t.Parallel()

	require.NotPanics(t, func() {
		require.Zero(t, (&Batch{}).TxHash())
		require.Zero(t, (*Batch)(nil).TxHash())
	})

	require.ErrorIs(t, (&Batch{}).Validate(), ErrInvalidBatch)
}

func TestValidateRejectsCancelWithoutFeeInputs(t *testing.T) {
	t.Parallel()

	f := newBatchFixture(t, 4, 3, 0, false)

	hash := f.batch.Tx.TxIn[0].PreviousOutPoint
	f.batch.Cancel = wire.NewMsgTx(BatchTxVersion)
	f.batch.Cancel.AddTxIn(wire.NewTxIn(&hash, nil, nil))
	f.batch.Cancel.AddTxOut(wire.NewTxOut(1_000, f.batch.Fee.PkScript()))

	err := f.batch.Validate()
	require.ErrorIs(t, err, ErrInvalidBatch)
	require.ErrorContains(t, err, "at least one fee input")
}

func TestValidateScriptErrorIsDeterministic(t *testing.T) {
	t.Parallel()

	for range 30 {
		err := validateBatchScripts(nil, nil)
		require.ErrorContains(t, err, "bridging script")
	}
}

// A signer that is told input 0 is a fee input signs it with the fee script's leaf and the fee
// scriptPubKey as prevout. Those signatures are worthless against the real chain data.
func TestRelabelledInputYieldsSignaturesThatDoNotSpend(t *testing.T) {
	t.Parallel()

	honest := newBatchFixture(t, 4, 2, 1, true)

	// the attacker's record: bridging input 0 relabelled as a fee input, cancel_b spending it too
	lie := newBatchFixture(t, 4, 2, 1, true)
	lie.batch.Groups[0] = GroupFee

	lie.batch.Cancel = wire.NewMsgTx(BatchTxVersion)

	for _, i := range lie.batch.feeInputIndexes() {
		lie.batch.Cancel.AddTxIn(wire.NewTxIn(&lie.batch.Tx.TxIn[i].PreviousOutPoint, nil, nil))
	}

	lie.batch.Cancel.AddTxOut(wire.NewTxOut(40_000, lie.batch.Fee.PkScript()))
	require.NoError(t, lie.batch.Validate())

	// the fee keys of the (shared) wallets sign the lie
	witnesses := lie.witnesses(t, []int{0, 1, 2})

	// 1. the signature over input 0 does not verify against the true prevouts and script
	trueHasher, err := NewSigHasher(honest.batch.Tx, []*wire.TxOut{
		wire.NewTxOut(honest.batch.Amounts[0], honest.batch.Bridge.PkScript()),
		wire.NewTxOut(honest.batch.Amounts[1], honest.batch.Bridge.PkScript()),
		wire.NewTxOut(honest.batch.Amounts[2], honest.batch.Fee.PkScript()),
	})
	require.NoError(t, err)

	feeWitness := witnesses[1]
	require.EqualValues(t, 0, feeWitness.Signatures[0].InputIndex)
	require.Error(t, trueHasher.Verify(feeWitness.PubKey, feeWitness.Signatures[0].Signature[:], 0, honest.batch.Fee))
	require.Error(t, trueHasher.Verify(feeWitness.PubKey, feeWitness.Signatures[0].Signature[:], 0, honest.batch.Bridge))
	require.Error(t, VerifyTapscriptSignature(feeWitness.PubKey, feeWitness.Signatures[0].Signature[:],
		honest.batch.Tx, []*wire.TxOut{
			wire.NewTxOut(honest.batch.Amounts[0], honest.batch.Bridge.PkScript()),
			wire.NewTxOut(honest.batch.Amounts[1], honest.batch.Bridge.PkScript()),
			wire.NewTxOut(honest.batch.Amounts[2], honest.batch.Fee.PkScript()),
		}, 0, honest.batch.Bridge))

	// 2. the cancel_b assembled from the lie does not pass the script interpreter against the
	// real outputs: its first input really spends a bridging output
	cancel, err := AssembleCancelWitnesses(lie.batch, witnesses)
	require.NoError(t, err)

	trueScripts := [][]byte{honest.batch.Bridge.PkScript(), honest.batch.Fee.PkScript()}
	trueAmounts := []int64{honest.batch.Amounts[0], honest.batch.Amounts[2]}
	prevouts := map[wire.OutPoint]*wire.TxOut{}

	for i, in := range cancel.TxIn {
		prevouts[in.PreviousOutPoint] = wire.NewTxOut(trueAmounts[i], trueScripts[i])
	}

	fetcher := txscript.NewMultiPrevOutFetcher(prevouts)
	hashes := txscript.NewTxSigHashes(cancel, fetcher)

	vm, err := txscript.NewEngine(trueScripts[0], cancel, 0, txscript.StandardVerifyFlags,
		nil, hashes, trueAmounts[0], fetcher)
	require.NoError(t, err)
	require.Error(t, vm.Execute(), "a fee-key signature cannot spend a bridging output")
}
