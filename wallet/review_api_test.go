package wallet

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestKeyNotInScriptIsASentinel(t *testing.T) {
	t.Parallel()

	f := newBatchFixture(t, 4, 2, 1, true)

	stranger, err := GenerateWallet()
	require.NoError(t, err)

	_, _, err = CreateTxWitness(f.batch, stranger)
	require.ErrorIs(t, err, ErrKeyNotInScript)

	payment, _, err := CreateTxWitness(f.batch, f.wallets[0])
	require.NoError(t, err)

	outside := &BitcoinKeyWitness{PubKey: stranger.MultiSig.PublicKey(), Signatures: payment.Signatures}
	err = outside.Verify(f.batch, outside.PubKey)
	require.ErrorIs(t, err, ErrKeyNotInScript)
	require.ErrorIs(t, err, ErrInvalidWitness)
}

func TestAssembleReportsShortInputsAndSkippedEntries(t *testing.T) {
	t.Parallel()

	f := newBatchFixture(t, 7, 2, 1, true)

	// 4 good payment witnesses (k = 5), 5 good fee witnesses; one more payment witness is
	// damaged on input 0, and an outsider's witness has an unknown key and an index of nothing
	ws := f.split(t, []int{0, 1, 2, 3, 4}, []int{0, 1, 2, 3, 4})
	damagedAt := 4 // validator 4's payment witness
	ws[damagedAt].Signatures[0].Signature[3] ^= 1

	stranger, err := GenerateWallet()
	require.NoError(t, err)

	ws = append(ws, &BitcoinKeyWitness{PubKey: stranger.MultiSig.PublicKey(), Signatures: []InputSignature{
		{InputIndex: 0, Signature: ws[0].Signatures[0].Signature},
		{InputIndex: 500},
	}})

	tx, report, err := AssembleTxWitnessesWithReport(f.batch, ws)
	require.Nil(t, tx)
	require.ErrorIs(t, err, ErrNotEnoughSignatures)
	require.ErrorContains(t, err, "input 0 has 4, needs 5")
	require.ErrorContains(t, err, "3 entries skipped")

	// input 0 and 2 are bridging (index order 0, 2 interleave with the fee input 1)
	require.Len(t, report.Valid, 3)

	require.ElementsMatch(t, []SkippedSignature{
		{Witness: damagedAt, PubKey: ws[damagedAt].PubKey, InputIndex: 0, Reason: SkipInvalidSig},
		{Witness: 10, PubKey: stranger.MultiSig.PublicKey(), InputIndex: 0, Reason: SkipKeyNotInScript},
		{Witness: 10, PubKey: stranger.MultiSig.PublicKey(), InputIndex: 500, Reason: SkipIndexOutOfRange},
	}, report.Skipped)

	// cancel_b entries are not garbage while assembling b, and the report of a success works too
	ok := f.split(t, []int{0, 1, 2, 3, 4}, []int{0, 1, 2, 3, 4})

	tx, report, err = AssembleTxWitnessesWithReport(f.batch, ok)
	require.NoError(t, err)
	require.NotNil(t, tx)
	require.Equal(t, []int{5, 5, 5}, report.Valid)
	require.Empty(t, report.Skipped)

	_, report, err = AssembleCancelWitnessesWithReport(f.batch, ok)
	require.NoError(t, err)
	require.Equal(t, []int{5}, report.Valid)
	require.Empty(t, report.Skipped)
}

func TestBatchVerifierChecksManyWitnessesOfOneRecord(t *testing.T) {
	t.Parallel()

	f := newBatchFixture(t, 7, 3, 1, true)

	record, err := EncodeBatch(f.batch)
	require.NoError(t, err)

	verifier, err := NewBatchVerifier(record)
	require.NoError(t, err)
	require.Equal(t, f.batch.TxHash(), verifier.Batch().TxHash())

	for _, w := range f.wallets {
		payment, fee, err := CreateTxWitness(f.batch, w)
		require.NoError(t, err)

		for _, c := range []struct {
			w   *BitcoinKeyWitness
			key XOnlyPubKey
		}{{payment, w.MultiSig.PublicKey()}, {fee, w.Fee.PublicKey()}} {
			raw, err := c.w.Encode()
			require.NoError(t, err)
			require.NoError(t, verifier.Verify(raw, c.key))
			require.NoError(t, VerifyBatchWitness(record, raw, c.key), "one-shot wrapper agrees")

			require.ErrorIs(t, verifier.Verify(raw[:len(raw)-1], c.key), ErrInvalidWitness)
			require.ErrorIs(t, verifier.Verify(raw, testKey(t, 99).PublicKey()), ErrInvalidWitness)
		}
	}

	_, err = NewBatchVerifier(record[:20])
	require.ErrorIs(t, err, ErrInvalidBatch)
}
