package wallet

import (
	"math/rand/v2"
	"testing"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// vsizeOf is the virtual size of a signed transaction by the definition: weight = 3 x stripped
// + full size, vsize = ceil(weight / 4).
func vsizeOf(tx *wire.MsgTx) int {
	return (3*tx.SerializeSizeStripped() + tx.SerializeSize() + 3) / 4
}

func batchVSizes(b *Batch) (int, int) {
	size := assembledVSize(b.Tx, func(i int) *MultiATaprootScript { return b.scriptOf(b.Groups[i]) })
	cancel := 0

	if b.Cancel != nil {
		cancel = assembledVSize(b.Cancel, func(int) *MultiATaprootScript { return b.Fee })
	}

	return size, cancel
}

func TestAssembledVSizeFormulaMatchesRealTransactions(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(51, 52))

	for _, tc := range []struct{ n, bridgeIn, feeIn int }{
		{1, 1, 1}, {4, 3, 1}, {4, 30, 2}, {5, 10, 3}, {7, 5, 2}, {10, 12, 1}, {20, 4, 2}, {20, 1, 1},
	} {
		f := newBatchFixture(t, tc.n, tc.bridgeIn, tc.feeIn, true)

		k := f.batch.Bridge.K()
		all := f.witnesses(t, rng.Perm(tc.n)[:k])

		b, cancel := assembleBoth(t, f, all)
		wantB, wantCancel := batchVSizes(f.batch)

		require.Equal(t, vsizeOf(b), wantB, "b, n=%d", tc.n)
		require.Equal(t, vsizeOf(cancel), wantCancel, "cancel_b, n=%d", tc.n)

		gotB, gotCancel, err := f.batch.SignedVSize()
		require.NoError(t, err)
		require.Equal(t, wantB, gotB)
		require.Equal(t, wantCancel, gotCancel)
	}
}

// batchWithInputs builds a batch like the format's size table: 4 P2TR outputs (two receivers and
// two changes), an anchor, a tag output and one fee input; total is the number of inputs including the fee input.
func batchWithInputs(t *testing.T, n, total int) *batchFixture {
	t.Helper()

	f := buildBatchFixture(t, n, total-1, 1, false)
	f.batch.Tx.TxOut = nil

	for range 4 {
		f.batch.Tx.AddTxOut(wire.NewTxOut(1_000, P2TRPkScript(f.batch.Bridge.OutputKey())))
	}

	// the P2A anchor (13 vB) and the 12-byte tag output (23 vB) of a real batch
	f.batch.Tx.AddTxOut(wire.NewTxOut(240, []byte{0x51, 0x02, 0x4e, 0x73}))
	f.batch.Tx.AddTxOut(wire.NewTxOut(0, append([]byte{0x6a, 0x0c}, make([]byte, 12)...)))

	return f
}

// The largest b that still fits 10,000 vB, per validator count, as in the size table of the
// format (4 outputs, so R = 2 receivers).
func TestValidateEnforcesTheTRUCSizeLimitAfterSigning(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ n, maxInputs int }{{4, 73}, {5, 61}, {7, 51}, {10, 39}, {20, 21}} {
		fits := batchWithInputs(t, tc.n, tc.maxInputs)
		require.NoError(t, fits.batch.Validate(), "n=%d, %d inputs", tc.n, tc.maxInputs)

		size, _ := batchVSizes(fits.batch)
		require.LessOrEqual(t, size, maxBatchVSize)

		over := batchWithInputs(t, tc.n, tc.maxInputs+1)
		err := over.batch.Validate()
		require.ErrorIs(t, err, ErrInvalidBatch, "n=%d, %d inputs", tc.n, tc.maxInputs+1)
		require.ErrorContains(t, err, "once signed")

		size, _ = batchVSizes(over.batch)
		require.Greater(t, size, maxBatchVSize)

		_, err = EncodeBatch(over.batch)
		require.ErrorIs(t, err, ErrInvalidBatch)
	}

	// the example of the review: 120 inputs, 4-of-3, is 4,986 stripped bytes but about 16,087 vB
	f := buildBatchFixture(t, 4, 119, 1, false)
	require.Less(t, f.batch.Tx.SerializeSizeStripped(), MaxBatchTxSize)
	require.ErrorIs(t, f.batch.Validate(), ErrInvalidBatch)
}

func TestValidateEnforcesTheSizeLimitOfCancel(t *testing.T) {
	t.Parallel()

	// b is small enough, but cancel_b has 40 inputs (5.3k vB) and 150 outputs (6.5k)
	f := newBatchFixture(t, 4, 1, 40, true)
	require.NoError(t, f.batch.Validate())

	for range 149 {
		f.batch.Cancel.AddTxOut(wire.NewTxOut(1_000, P2TRPkScript(f.batch.Fee.OutputKey())))
	}

	require.Less(t, f.batch.Cancel.SerializeSizeStripped(), MaxBatchTxSize)

	err := f.batch.Validate()
	require.ErrorIs(t, err, ErrInvalidBatch)
	require.ErrorContains(t, err, "cancel_b would have")
}

func TestValidateRejectsOutputsAboveInputs(t *testing.T) {
	t.Parallel()

	f := newBatchFixture(t, 4, 2, 1, true)
	total := f.batch.Amounts[0] + f.batch.Amounts[1] + f.batch.Amounts[2]

	// exactly spending everything is fine, one satoshi more is not
	f.batch.Tx.TxOut = []*wire.TxOut{wire.NewTxOut(total, f.batch.Bridge.PkScript())}
	require.NoError(t, f.batch.Validate())

	f.batch.Tx.TxOut[0].Value = total + 1
	err := f.batch.Validate()
	require.ErrorIs(t, err, ErrInvalidBatch)
	require.ErrorContains(t, err, "pays")

	_, err = EncodeBatch(f.batch)
	require.ErrorIs(t, err, ErrInvalidBatch)

	// several outputs add up
	f.batch.Tx.TxOut = []*wire.TxOut{
		wire.NewTxOut(total, f.batch.Bridge.PkScript()), wire.NewTxOut(1, f.batch.Bridge.PkScript()),
	}
	require.ErrorIs(t, f.batch.Validate(), ErrInvalidBatch)

	// cancel_b may pay at most b's fee input
	g := newBatchFixture(t, 4, 2, 1, true)
	feeAmount := g.batch.Amounts[g.batch.feeInputIndexes()[0]]

	g.batch.Cancel.TxOut[0].Value = feeAmount
	require.NoError(t, g.batch.Validate())

	g.batch.Cancel.TxOut[0].Value = feeAmount + 1
	err = g.batch.Validate()
	require.ErrorIs(t, err, ErrInvalidBatch)
	require.ErrorContains(t, err, "cancel_b pays")

	// totals above the supply are rejected without overflowing
	h := newBatchFixture(t, 4, 2, 1, false)
	for i := range h.batch.Amounts {
		h.batch.Amounts[i] = maxSatoshi
	}

	h.batch.Tx.TxOut = []*wire.TxOut{wire.NewTxOut(maxSatoshi, h.batch.Bridge.PkScript())}
	require.ErrorIs(t, h.batch.Validate(), ErrInvalidBatch)

	h.batch.Tx.TxOut = []*wire.TxOut{
		wire.NewTxOut(maxSatoshi, h.batch.Bridge.PkScript()), wire.NewTxOut(maxSatoshi, h.batch.Bridge.PkScript()),
	}
	h.batch.Amounts = []int64{maxSatoshi, 1, 1}
	require.ErrorIs(t, h.batch.Validate(), ErrInvalidBatch)
}

func TestValidateRejectsNilTransactionEntries(t *testing.T) {
	t.Parallel()

	for name, mutate := range map[string]func(b *Batch){
		"nil input of b":       func(b *Batch) { b.Tx.TxIn[1] = nil },
		"nil output of b":      func(b *Batch) { b.Tx.TxOut[0] = nil },
		"nil input of cancel":  func(b *Batch) { b.Cancel.TxIn[0] = nil },
		"nil output of cancel": func(b *Batch) { b.Cancel.TxOut[0] = nil },
		"nil input slice":      func(b *Batch) { b.Tx.TxIn = []*wire.TxIn{nil} },
		"nil cancel inputs": func(b *Batch) {
			b.Cancel.TxIn = []*wire.TxIn{nil}
		},
	} {
		f := newBatchFixture(t, 4, 2, 1, true)
		mutate(f.batch)

		require.NotPanics(t, func() {
			require.ErrorIs(t, f.batch.Validate(), ErrInvalidBatch, name)

			_, err := EncodeBatch(f.batch)
			require.ErrorIs(t, err, ErrInvalidBatch, name)

			_, _, err = CreateTxWitness(f.batch, f.wallets[0])
			require.ErrorIs(t, err, ErrInvalidBatch, name)

			_, err = AssembleTxWitnesses(f.batch, nil)
			require.ErrorIs(t, err, ErrInvalidBatch, name)
		}, name)
	}
}
