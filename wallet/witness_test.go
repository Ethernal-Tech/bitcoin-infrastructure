package wallet

import (
	"bytes"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBitcoinKeyWitnessRoundTrip(t *testing.T) {
	t.Parallel()

	f := newBatchFixture(t, 4, 2, 1, true)

	payment, fee, err := CreateTxWitness(f.batch, f.wallets[0])
	require.NoError(t, err)

	for _, w := range []*BitcoinKeyWitness{payment, fee, {PubKey: payment.PubKey}} {
		encoded, err := w.Encode()
		require.NoError(t, err)

		got, err := DecodeBitcoinKeyWitness(encoded)
		require.NoError(t, err)
		require.Equal(t, w.PubKey, got.PubKey)
		require.Len(t, got.Signatures, len(w.Signatures))

		for i := range w.Signatures {
			require.Equal(t, w.Signatures[i], got.Signatures[i])
		}
	}

	// payment: 2 bridging inputs; fee: 1 fee input of b and 1 of cancel_b; sizes 33 + 66 m
	encoded, err := payment.Encode()
	require.NoError(t, err)
	require.Len(t, encoded, 32+1+2*66)
	require.Equal(t, f.wallets[0].MultiSig.PublicKey().Bytes(), encoded[:32])
	require.Equal(t, byte(2), encoded[32])

	encoded, err = fee.Encode()
	require.NoError(t, err)
	require.Len(t, encoded, 165, "one fee input: 33 + 2 x 66")
}

func TestBitcoinKeyWitnessLayout(t *testing.T) {
	t.Parallel()

	key := testKey(t, 1).PublicKey()
	sig := InputSignature{InputIndex: 0x0102}

	for i := range sig.Signature {
		sig.Signature[i] = byte(i)
	}

	encoded, err := (&BitcoinKeyWitness{PubKey: key, Signatures: []InputSignature{sig}}).Encode()
	require.NoError(t, err)

	want := append(key.Bytes(), 0x01, 0x02, 0x01) // count 1, index 0x0102 little endian
	want = append(want, sig.Signature[:]...)
	require.Equal(t, want, encoded)
}

func TestDecodeBitcoinKeyWitnessRejects(t *testing.T) {
	t.Parallel()

	key := testKey(t, 1).PublicKey()
	entry := bytes.Repeat([]byte{7}, 66)

	valid := append(append(key.Bytes(), 1), entry...)

	_, err := DecodeBitcoinKeyWitness(valid)
	require.NoError(t, err)

	offCurve := bytes.Repeat([]byte{0xff}, 32)

	for name, data := range map[string][]byte{
		"empty":                    nil,
		"short key":                key.Bytes()[:31],
		"key only":                 key.Bytes(),
		"key not on the curve":     append(append(bytes.Clone(offCurve), 1), entry...),
		"entry one byte short":     valid[:len(valid)-1],
		"trailing byte":            append(bytes.Clone(valid), 0),
		"count above entries":      append(append(key.Bytes(), 2), entry...),
		"count below entries":      append(append(key.Bytes(), 0), entry...),
		"count 81":                 append(append(key.Bytes(), 81), bytes.Repeat(entry, 81)...),
		"count 2^32 claimed":       append(append(key.Bytes(), 0xfe, 0, 0, 0, 1), entry...),
		"count 2^64-1 claimed":     append(append(key.Bytes(), bytes.Repeat([]byte{0xff}, 9)...), entry...),
		"non-canonical count":      append(append(key.Bytes(), 0xfd, 1, 0), entry...),
		"truncated CompactSize":    append(key.Bytes(), 0xfd, 1),
		"non-canonical zero count": append(key.Bytes(), 0xfd, 0, 0),
	} {
		_, err := DecodeBitcoinKeyWitness(data)
		require.ErrorIs(t, err, ErrInvalidWitness, name)
	}

	// the cap itself is allowed
	at80 := append(append(key.Bytes(), 80), bytes.Repeat(entry, 80)...)
	got, err := DecodeBitcoinKeyWitness(at80)
	require.NoError(t, err)
	require.Len(t, got.Signatures, 80)

	encoded, err := got.Encode()
	require.NoError(t, err)
	require.Equal(t, at80, encoded)

	got.Signatures = append(got.Signatures, InputSignature{})
	_, err = got.Encode()
	require.ErrorIs(t, err, ErrInvalidWitness)

	_, err = (*BitcoinKeyWitness)(nil).Encode()
	require.ErrorIs(t, err, ErrInvalidWitness)
}

func TestVerifyAcceptsEveryValidatorOfEveryShape(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		n, bridgeIn, feeIn int
		withCancel         bool
	}{
		{4, 2, 1, true}, {7, 3, 2, true}, {10, 5, 1, false}, {20, 1, 1, true}, {4, 0, 1, true}, {4, 3, 0, false},
	} {
		f := newBatchFixture(t, tc.n, tc.bridgeIn, tc.feeIn, tc.withCancel)
		record, err := EncodeBatch(f.batch)
		require.NoError(t, err)

		for i, w := range f.wallets {
			payment, fee, err := CreateTxWitness(f.batch, w)
			require.NoError(t, err)
			require.Len(t, payment.Signatures, tc.bridgeIn)

			wantFee := tc.feeIn
			if tc.withCancel {
				wantFee += tc.feeIn
			}

			require.Len(t, fee.Signatures, wantFee)

			require.NoError(t, payment.Verify(f.batch, w.MultiSig.PublicKey()), "validator %d", i)
			require.NoError(t, fee.Verify(f.batch, w.Fee.PublicKey()), "validator %d", i)

			// the same through raw bytes, as the precompile gets them
			raw, err := fee.Encode()
			require.NoError(t, err)
			require.NoError(t, VerifyBatchWitness(record, raw, w.Fee.PublicKey()))
		}
	}
}

type verifyCase struct {
	w          *BitcoinKeyWitness
	registered XOnlyPubKey
	contains   string
}

func TestVerifyRejects(t *testing.T) {
	t.Parallel()

	f := newBatchFixture(t, 4, 2, 2, true)

	payment, fee, err := CreateTxWitness(f.batch, f.wallets[0])
	require.NoError(t, err)
	require.Len(t, payment.Signatures, 2)
	require.Len(t, fee.Signatures, 4)

	_, otherFee, err := CreateTxWitness(f.batch, f.wallets[1])
	require.NoError(t, err)

	clone := func(w *BitcoinKeyWitness) *BitcoinKeyWitness {
		return &BitcoinKeyWitness{PubKey: w.PubKey, Signatures: append([]InputSignature(nil), w.Signatures...)}
	}

	outsider := testKey(t, 99).PublicKey()

	for name, tc := range map[string]verifyCase{
		"wrong registered key":   {payment, f.wallets[1].MultiSig.PublicKey(), "registered"},
		"payment key as fee key": {payment, fee.PubKey, "registered"},
		"key in neither script": {
			&BitcoinKeyWitness{PubKey: outsider, Signatures: payment.Signatures}, outsider, "neither the bridging nor the fee script",
		},
		"nil witness": {nil, payment.PubKey, "nil witness"},
		"missing signature": {
			&BitcoinKeyWitness{PubKey: fee.PubKey, Signatures: fee.Signatures[:3]}, fee.PubKey, "3 signatures",
		},
		"extra signature": {
			&BitcoinKeyWitness{PubKey: payment.PubKey, Signatures: append(clone(payment).Signatures, payment.Signatures[0])},
			payment.PubKey, "3 signatures",
		},
		"fee witness without cancel entries": {
			&BitcoinKeyWitness{PubKey: fee.PubKey, Signatures: fee.Signatures[:2]}, fee.PubKey, "2 signatures",
		},
		"no signatures": {&BitcoinKeyWitness{PubKey: payment.PubKey}, payment.PubKey, "0 signatures"},
		"swapped entries": func() verifyCase {
			w := clone(payment)
			w.Signatures[0], w.Signatures[1] = w.Signatures[1], w.Signatures[0]

			return verifyCase{w, w.PubKey, "input index"}
		}(),
		"duplicate index": func() verifyCase {
			w := clone(payment)
			w.Signatures[1] = w.Signatures[0]

			return verifyCase{w, w.PubKey, "input index"}
		}(),
		"signature of another key": func() verifyCase {
			w := clone(fee)
			w.Signatures[1] = otherFee.Signatures[1]

			return verifyCase{w, w.PubKey, "signature 1"}
		}(),
	} {
		err := tc.w.Verify(f.batch, tc.registered)
		require.ErrorIs(t, err, ErrInvalidWitness, name)
		require.ErrorContains(t, err, tc.contains, name)
	}

	// a signature moved to another input, a flipped bit, a high-index entry
	moved := clone(fee)
	moved.Signatures[0].Signature, moved.Signatures[1].Signature = moved.Signatures[1].Signature, moved.Signatures[0].Signature
	require.ErrorContains(t, moved.Verify(f.batch, moved.PubKey), "signature 0")

	flipped := clone(payment)
	flipped.Signatures[1].Signature[10] ^= 1
	require.ErrorContains(t, flipped.Verify(f.batch, flipped.PubKey), "signature 1")

	foreign := clone(payment)
	foreign.Signatures[1].InputIndex = 0xffff
	require.ErrorContains(t, foreign.Verify(f.batch, foreign.PubKey), "input index")

	// a signature made for another batch (other amounts) does not verify against this one
	g := newBatchFixture(t, 4, 2, 2, true)
	g.batch.Amounts[0]++

	changed, _, err := CreateTxWitness(g.batch, g.wallets[0])
	require.NoError(t, err)
	require.ErrorContains(t, changed.Verify(f.batch, changed.PubKey), "signature 0")

	// a batch that is itself invalid is rejected
	broken := newBatchFixture(t, 4, 2, 2, true)
	broken.batch.Groups[0] = 5
	require.ErrorIs(t, payment.Verify(broken.batch, payment.PubKey), ErrInvalidBatch)

	// raw bytes: bad record, bad witness
	record, err := EncodeBatch(f.batch)
	require.NoError(t, err)

	raw, err := payment.Encode()
	require.NoError(t, err)

	require.ErrorIs(t, VerifyBatchWitness(record[:10], raw, payment.PubKey), ErrInvalidBatch)
	require.ErrorIs(t, VerifyBatchWitness(record, raw[:40], payment.PubKey), ErrInvalidWitness)
}

func TestCreateTxWitnessRandomAuxButSameDigest(t *testing.T) {
	t.Parallel()

	f := newBatchFixture(t, 7, 3, 1, true)

	first, _, err := CreateTxWitness(f.batch, f.wallets[2])
	require.NoError(t, err)

	second, _, err := CreateTxWitness(f.batch, f.wallets[2])
	require.NoError(t, err)

	require.Len(t, first.Signatures, 3)

	for i := range first.Signatures {
		require.NotEqual(t, first.Signatures[i].Signature, second.Signatures[i].Signature, "fresh aux_rand")
	}

	require.NoError(t, first.Verify(f.batch, first.PubKey))
	require.NoError(t, second.Verify(f.batch, second.PubKey))

	// signatures made over a different amount do not verify: the sighash is the batch's own
	other := newBatchFixture(t, 7, 3, 1, true)
	other.batch.Amounts[0] += 1

	sigs, _, err := CreateTxWitness(other.batch, other.wallets[2])
	require.NoError(t, err)
	require.Error(t, sigs.Verify(f.batch, sigs.PubKey))
}

func TestCreateTxWitnessRejects(t *testing.T) {
	t.Parallel()

	f := newBatchFixture(t, 4, 2, 1, true)

	_, _, err := CreateTxWitness(f.batch, nil)
	require.Error(t, err)

	_, _, err = CreateTxWitness(f.batch, &Wallet{})
	require.Error(t, err)

	// a wallet whose keys are not in the batch's scripts
	stranger, err := GenerateWallet()
	require.NoError(t, err)

	_, _, err = CreateTxWitness(f.batch, stranger)
	require.ErrorContains(t, err, "the bridging script of the batch")

	// the keys of the wallet are in the wrong scripts
	swapped := &Wallet{MultiSig: f.wallets[0].Fee, Fee: f.wallets[0].MultiSig}

	_, _, err = CreateTxWitness(f.batch, swapped)
	require.ErrorContains(t, err, "the bridging script of the batch")

	f.batch.Groups[0] = 9
	_, _, err = CreateTxWitness(f.batch, f.wallets[0])
	require.ErrorIs(t, err, ErrInvalidBatch)
}

func TestCreateTxWitnessSignsOnlyItsOwnGroup(t *testing.T) {
	t.Parallel()

	f := newBatchFixture(t, 4, 3, 2, true)

	payment, fee, err := CreateTxWitness(f.batch, f.wallets[3])
	require.NoError(t, err)

	paymentIdx := make([]int, 0, len(payment.Signatures))
	feeIdx := make([]int, 0, len(fee.Signatures))

	for _, s := range payment.Signatures {
		paymentIdx = append(paymentIdx, int(s.InputIndex))
	}

	for _, s := range fee.Signatures {
		feeIdx = append(feeIdx, int(s.InputIndex))
	}

	// the groups interleave: inputs 0,2,4 are bridging and 1,3 fee; cancel_b is 5,6
	require.Equal(t, []int{0, 2, 4}, paymentIdx)
	require.Equal(t, []int{1, 3, 5, 6}, feeIdx)
}

func TestRandomizedOrderOfWitnessesDoesNotChangeResult(t *testing.T) {
	t.Parallel()

	f := newBatchFixture(t, 7, 3, 1, true)
	rng := rand.New(rand.NewPCG(1, 2))

	all := f.witnesses(t, []int{0, 1, 2, 3, 4, 5, 6})

	want, err := AssembleTxWitnesses(f.batch, all)
	require.NoError(t, err)

	for range 20 {
		got, err := AssembleTxWitnesses(f.batch, shuffled(rng, all))
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
}
