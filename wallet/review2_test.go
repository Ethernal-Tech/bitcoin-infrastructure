package wallet

import (
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

// Mutating the batch a verifier returns, or the batch it was built from, must not change what
// the verifier accepts.
func TestBatchVerifierIsIsolatedFromCallerMutation(t *testing.T) {
	t.Parallel()

	f := newBatchFixture(t, 4, 2, 1, true)

	record, err := EncodeBatch(f.batch)
	require.NoError(t, err)

	verifier, err := NewBatchVerifier(record)
	require.NoError(t, err)

	_, fee, err := CreateTxWitness(f.batch, f.wallets[0])
	require.NoError(t, err)

	// a fee witness without its cancel_b entry is rejected
	short := &BitcoinKeyWitness{PubKey: fee.PubKey, Signatures: fee.Signatures[:1]}
	rawShort, err := short.Encode()
	require.NoError(t, err)

	rawFull, err := fee.Encode()
	require.NoError(t, err)

	require.Error(t, verifier.Verify(rawShort, fee.PubKey))
	require.NoError(t, verifier.Verify(rawFull, fee.PubKey))

	got := verifier.Batch()
	got.Cancel = nil
	got.Groups = got.Groups[:1]
	got.Tx.TxIn[0].Sequence = 1
	got.Amounts[0] = 1
	got.Fee = got.Bridge

	require.Error(t, verifier.Verify(rawShort, fee.PubKey), "cancel_b signatures are still required")
	require.NoError(t, verifier.Verify(rawFull, fee.PubKey))
	require.NotNil(t, verifier.Batch().Cancel)
	require.Len(t, verifier.Batch().Groups, 3)

	// the same for a batch mutated after the hashers were built from it
	h, err := newBatchHashers(f.batch)
	require.NoError(t, err)

	f.batch.Cancel = nil
	f.batch.Groups[2] = GroupBridging

	require.Error(t, h.verify(short, fee.PubKey))
	require.NoError(t, h.verify(fee, fee.PubKey))
}

// The skipped set must not depend on the order of the witnesses, also when the same key sent a
// valid signature and an invalid one for the same input.
func TestAssembleReportSkippedSetIsIndependentOfOrder(t *testing.T) {
	t.Parallel()

	f := newBatchFixture(t, 7, 2, 1, true)
	rng := rand.New(rand.NewPCG(31, 32))

	ws := f.split(t, []int{0, 1, 2, 3, 4}, []int{0, 1, 2, 3, 4})

	// validator 0 also sent a second witness whose signature for input 0 is invalid, and
	// whichever signature bytes it has (smaller or larger than the valid one) it must be reported
	for _, flip := range []int{0, 63} {
		bad := &BitcoinKeyWitness{PubKey: ws[0].PubKey, Signatures: slices.Clone(ws[0].Signatures)}
		bad.Signatures[0].Signature[flip] ^= 0xff

		ws = append(ws, bad)
	}

	type key struct {
		pub    XOnlyPubKey
		input  uint16
		reason string
	}

	collect := func(in []*BitcoinKeyWitness) []key {
		_, report, err := AssembleTxWitnessesWithReport(f.batch, in)
		require.NoError(t, err)

		out := make([]key, 0, len(report.Skipped))
		for _, s := range report.Skipped {
			out = append(out, key{s.PubKey, s.InputIndex, s.Reason})
		}

		slices.SortFunc(out, func(a, b key) int {
			if c := slices.Compare(a.pub[:], b.pub[:]); c != 0 {
				return c
			}

			return int(a.input) - int(b.input)
		})

		return out
	}

	want := collect(ws)
	require.Len(t, want, 2, "both invalid signatures are reported")

	for range 50 {
		require.Equal(t, want, collect(shuffled(rng, ws)))
	}
}
