package wallet

import (
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// assembleBoth assembles b and cancel_b and runs the script interpreter over every input.
func assembleBoth(t *testing.T, f *batchFixture, witnesses []*BitcoinKeyWitness) (*wire.MsgTx, *wire.MsgTx) {
	t.Helper()

	b, err := AssembleTxWitnesses(f.batch, witnesses)
	require.NoError(t, err)

	cancel, err := AssembleCancelWitnesses(f.batch, witnesses)
	require.NoError(t, err)

	requireBatchValid(t, f.batch, b, cancel)

	return b, cancel
}

func TestAssembleKOfNInRandomOrder(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ n, k, bridgeIn, feeIn int }{
		{4, 3, 2, 1}, {5, 4, 3, 2}, {7, 5, 3, 1}, {10, 7, 4, 2}, {20, 14, 1, 1}, {1, 1, 1, 1},
	} {
		f := newBatchFixture(t, tc.n, tc.bridgeIn, tc.feeIn, true)
		require.Equal(t, tc.k, f.batch.Bridge.K())

		rng := rand.New(rand.NewPCG(uint64(tc.n), 7))

		// different validators sign the payment and the fee witnesses, and they arrive mixed
		witnesses := shuffled(rng, f.split(t, randomSubset(rng, tc.n, tc.k), randomSubset(rng, tc.n, tc.k)))

		b, cancel := assembleBoth(t, f, witnesses)

		for _, in := range append(append([]*wire.TxIn{}, b.TxIn...), cancel.TxIn...) {
			require.Len(t, in.Witness, tc.n+2, "one item per key, the leaf and the control block")
			require.Equal(t, tc.k, signatureCount(in.Witness), "exactly k signatures")
		}

		// the stack lists the keys in reverse script order and ends with the leaf and the control block
		for i, in := range b.TxIn {
			script := f.batch.scriptOf(f.batch.Groups[i])
			require.Equal(t, script.Leaf(), in.Witness[tc.n])
			require.Equal(t, script.ControlBlock(), in.Witness[tc.n+1])
		}

		// the unsigned parts are untouched, so the txid is the batch hash
		require.Equal(t, f.batch.TxHash(), b.TxHash())
		require.Equal(t, f.batch.Cancel.TxHash(), cancel.TxHash())
		require.Empty(t, f.batch.Tx.TxIn[0].Witness, "the batch is not modified")
	}
}

func TestAssemblePutsSignaturesAtReverseKeyPositions(t *testing.T) {
	t.Parallel()

	f := newBatchFixture(t, 4, 1, 1, false)
	script := f.batch.Bridge

	// validators whose payment keys sit at script positions 1, 2 and 3
	var positions []int

	for i, w := range f.wallets {
		if p := script.KeyIndex(w.MultiSig.PublicKey()); p >= 1 {
			positions = append(positions, i)
		}
	}

	require.Len(t, positions, 3)

	b, err := AssembleTxWitnesses(f.batch, f.split(t, positions, []int{0, 1, 2}))
	require.NoError(t, err)

	stack := b.TxIn[0].Witness
	require.Empty(t, stack[3], "script position 0 is the last key item and did not sign")

	for position := 1; position <= 3; position++ {
		require.Len(t, stack[3-position], SignatureSize, "script position %d", position)
	}
}

func TestAssembleUsesTheLowestKeyPositionsWhenMoreSign(t *testing.T) {
	t.Parallel()

	f := newBatchFixture(t, 7, 2, 1, true)
	rng := rand.New(rand.NewPCG(3, 4))

	all := shuffled(rng, f.witnesses(t, []int{0, 1, 2, 3, 4, 5, 6}))

	b, _ := assembleBoth(t, f, all)

	for i, in := range b.TxIn {
		script := f.batch.scriptOf(f.batch.Groups[i])

		for position := range script.N() {
			item := in.Witness[script.N()-1-position]
			if position < script.K() {
				require.Len(t, item, SignatureSize, "input %d position %d", i, position)
			} else {
				require.Empty(t, item, "input %d position %d", i, position)
			}
		}
	}

	// extra signatures do not change the result either: all 7, or the k lowest positions only
	var lowest []int

	for position := range f.batch.Bridge.K() {
		for i, w := range f.wallets {
			if f.batch.Bridge.KeyIndex(w.MultiSig.PublicKey()) == position {
				lowest = append(lowest, i)
			}
		}
	}

	again, err := AssembleTxWitnesses(f.batch, f.split(t, lowest, []int{0, 1, 2, 3, 4, 5, 6}))
	require.NoError(t, err)

	for _, i := range f.batch.bridgingInputIndexesForTest() {
		for position := range f.batch.Bridge.K() {
			require.Len(t, again.TxIn[i].Witness[f.batch.Bridge.N()-1-position], SignatureSize)
		}
	}
}

func (b *Batch) bridgingInputIndexesForTest() []int {
	var out []int

	for i, g := range b.Groups {
		if g == GroupBridging {
			out = append(out, i)
		}
	}

	return out
}

func TestAssembleFailsBelowQuorumPerGroup(t *testing.T) {
	t.Parallel()

	f := newBatchFixture(t, 7, 2, 1, true)
	rng := rand.New(rand.NewPCG(5, 6))
	all := []int{0, 1, 2, 3, 4, 5, 6}

	// 4 of 7 payment witnesses (k = 5), enough fee witnesses: b cannot be assembled
	witnesses := f.split(t, randomSubset(rng, 7, 4), all)

	_, err := AssembleTxWitnesses(f.batch, witnesses)
	require.ErrorIs(t, err, ErrNotEnoughSignatures)
	require.ErrorContains(t, err, "has 4, needs 5")

	// 4 fee witnesses: the fee input of b and cancel_b both lack one signature
	witnesses = f.split(t, all, randomSubset(rng, 7, 4))

	_, err = AssembleTxWitnesses(f.batch, witnesses)
	require.ErrorIs(t, err, ErrNotEnoughSignatures)

	_, err = AssembleCancelWitnesses(f.batch, witnesses)
	require.ErrorIs(t, err, ErrNotEnoughSignatures)

	// exactly k of each assembles
	_, _ = assembleBoth(t, f, f.split(t, randomSubset(rng, 7, 5), randomSubset(rng, 7, 5)))

	// no witnesses at all, a nil entry and a witness without signatures
	for _, ws := range [][]*BitcoinKeyWitness{nil, {nil}, {{PubKey: f.wallets[0].MultiSig.PublicKey()}}} {
		_, err = AssembleTxWitnesses(f.batch, ws)
		require.ErrorIs(t, err, ErrNotEnoughSignatures)
	}
}

func TestAssembleCountsAValidatorOnce(t *testing.T) {
	t.Parallel()

	f := newBatchFixture(t, 4, 1, 1, false)

	// k = 3: two validators, one of them listed three times, is still two signers
	payment := f.split(t, []int{0, 1}, []int{0, 1, 2})
	payment = append(payment, payment[0], payment[0], payment[1])

	_, err := AssembleTxWitnesses(f.batch, payment)
	require.ErrorIs(t, err, ErrNotEnoughSignatures)
}

// byPosition returns the wallet indexes ordered by the position of their key in the script of the
// group, so the first ones are the keys the assembly prefers.
func byPosition(f *batchFixture, group InputGroup) []int {
	order := make([]int, len(f.wallets))
	position := make([]int, len(f.wallets))

	for i, w := range f.wallets {
		order[i] = i
		position[i] = f.batch.scriptOf(group).KeyIndex(w.keyOf(group))
	}

	slices.SortFunc(order, func(a, b int) int { return position[a] - position[b] })

	return order
}

func (w *Wallet) keyOf(group InputGroup) XOnlyPubKey {
	if group == GroupFee {
		return w.Fee.PublicKey()
	}

	return w.MultiSig.PublicKey()
}

// The two lowest key positions of each script send damaged witnesses, the other five (exactly k)
// are good. The assembly prefers the lowest positions, so it only succeeds when it verifies
// each signature and skips the damaged ones.
func TestAssembleSkipsGarbageWitnesses(t *testing.T) {
	t.Parallel()

	damage := map[string]func(w *BitcoinKeyWitness){
		"flipped signature bit": func(w *BitcoinKeyWitness) { w.Signatures[0].Signature[5] ^= 1 },
		"zero signature":        func(w *BitcoinKeyWitness) { w.Signatures[0].Signature = [SignatureSize]byte{} },
		"every signature broken": func(w *BitcoinKeyWitness) {
			for i := range w.Signatures {
				w.Signatures[i].Signature[63] ^= 0x80
			}
		},
		"signatures swapped": func(w *BitcoinKeyWitness) {
			w.Signatures[0].Signature, w.Signatures[1].Signature = w.Signatures[1].Signature, w.Signatures[0].Signature
		},
		"entries for the wrong inputs": func(w *BitcoinKeyWitness) {
			w.Signatures[0].InputIndex, w.Signatures[1].InputIndex = w.Signatures[1].InputIndex, w.Signatures[0].InputIndex
		},
		"index out of range": func(w *BitcoinKeyWitness) {
			for i := range w.Signatures {
				w.Signatures[i].InputIndex = 0xffff - uint16(i)
			}
		},
		"index of another group": func(w *BitcoinKeyWitness) { w.Signatures[0].InputIndex = 1 },
		"emptied":                func(w *BitcoinKeyWitness) { w.Signatures = nil },
	}

	// damage that spoils every entry, so the damaged validators contribute to no input
	unusable := map[string]bool{"every signature broken": true, "index out of range": true, "emptied": true}

	for name, apply := range damage {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newBatchFixture(t, 7, 3, 2, true)
			rng := rand.New(rand.NewPCG(8, 9))

			paymentOrder, feeOrder := byPosition(f, GroupBridging), byPosition(f, GroupFee)

			bad := f.split(t, paymentOrder[:2], feeOrder[:2])
			for _, w := range bad {
				apply(w)
			}

			good := f.split(t, paymentOrder[2:], feeOrder[2:])

			b, cancel := assembleBoth(t, f, shuffled(rng, append(bad, good...)))

			for _, in := range append(append([]*wire.TxIn{}, b.TxIn...), cancel.TxIn...) {
				require.Equal(t, 5, signatureCount(in.Witness))

				if unusable[name] {
					require.Empty(t, in.Witness[6], "position 0 is garbage and unused")
					require.Empty(t, in.Witness[5], "position 1 is garbage and unused")
				}
			}
		})
	}
}

func TestAssembleSkipsOneGarbageSignatureWhenItIsNeeded(t *testing.T) {
	t.Parallel()

	f := newBatchFixture(t, 7, 2, 1, true)
	rng := rand.New(rand.NewPCG(10, 11))

	// 5 payment and 5 fee witnesses; garbage replaces one signature of one of them
	payment := f.split(t, []int{0, 1, 2, 3, 4, 5}, []int{0, 1, 2, 3, 4})
	payment[5].Signatures[0].Signature[0] ^= 1 // validator 5's signature for input 0

	// validators 0..4 are complete, validator 5 is broken on one input only: fine
	b, _ := assembleBoth(t, f, shuffled(rng, payment))
	require.NotNil(t, b)

	// now the garbage signature belongs to one of the only k = 5 signers
	only5 := f.split(t, []int{0, 1, 2, 3, 4}, []int{0, 1, 2, 3, 4})
	only5[2].Signatures[1].Signature[7] ^= 1

	_, err := AssembleTxWitnesses(f.batch, shuffled(rng, only5))
	require.ErrorIs(t, err, ErrNotEnoughSignatures)
	require.ErrorContains(t, err, "has 4, needs 5")

	// a validator's broken signature for one input does not cost its signatures for the others:
	// the sixth signer makes up the quorum of input 1 and input 0 is covered by the five
	fixed := slices.Concat(only5, f.split(t, []int{5}, nil))

	b, err = AssembleTxWitnesses(f.batch, shuffled(rng, fixed))
	require.NoError(t, err)
	requireBatchValid(t, f.batch, b, nil)
}

func TestAssembleIgnoresSignaturesOfOtherInputsAndKeys(t *testing.T) {
	t.Parallel()

	f := newBatchFixture(t, 4, 2, 1, true)

	good := f.split(t, []int{0, 1, 2}, []int{0, 1, 2})

	// validator 3's payment signature replayed on input 1 and under its fee witness: both wrong
	stolen, _, err := CreateTxWitness(f.batch, f.wallets[3])
	require.NoError(t, err)

	replay := &BitcoinKeyWitness{PubKey: stolen.PubKey, Signatures: []InputSignature{
		{InputIndex: 1, Signature: stolen.Signatures[0].Signature},
	}}

	// a witness of a key outside both scripts, with perfectly formed signatures for every input
	outsider, err := GenerateWallet()
	require.NoError(t, err)

	forged := &BitcoinKeyWitness{PubKey: outsider.MultiSig.PublicKey()}
	forged.Signatures = append(forged.Signatures, good[0].Signatures...)

	for _, ws := range [][]*BitcoinKeyWitness{append(good[:2:2], replay, forged), append(good[:3:3], good[5], replay, forged)} {
		_, err = AssembleTxWitnesses(f.batch, ws)
		require.ErrorIs(t, err, ErrNotEnoughSignatures)
	}

	// with the quorum present, the same noise changes nothing
	b, cancel := assembleBoth(t, f, append(append([]*BitcoinKeyWitness{replay, forged}, good...), replay))
	require.Len(t, b.TxIn, 3)
	require.Len(t, cancel.TxIn, 1)
}

func TestAssembleCancelOnlyNeedsFeeSignaturesForCancel(t *testing.T) {
	t.Parallel()

	f := newBatchFixture(t, 4, 2, 1, true)
	fee := f.split(t, nil, []int{0, 1, 2})

	// b cannot be assembled without payment signatures, cancel_b needs none of them
	_, err := AssembleTxWitnesses(f.batch, fee)
	require.ErrorIs(t, err, ErrNotEnoughSignatures)

	cancel, err := AssembleCancelWitnesses(f.batch, fee)
	require.NoError(t, err)
	require.Len(t, cancel.TxIn, 1)

	// without the cancel entries of the fee witnesses, cancel_b fails and b works
	b, err := AssembleTxWitnesses(f.batch, f.split(t, []int{0, 1, 2}, []int{0, 1, 2}))
	require.NoError(t, err)

	for _, w := range fee {
		w.Signatures = w.Signatures[:1]
	}

	_, err = AssembleCancelWitnesses(f.batch, fee)
	require.ErrorIs(t, err, ErrNotEnoughSignatures)
	require.NotNil(t, b)

	// a batch without cancel_b
	g := newBatchFixture(t, 4, 2, 1, false)

	_, err = AssembleCancelWitnesses(g.batch, g.witnesses(t, []int{0, 1, 2}))
	require.ErrorIs(t, err, ErrInvalidBatch)
}

func TestAssembleRejectsInvalidBatch(t *testing.T) {
	t.Parallel()

	f := newBatchFixture(t, 4, 2, 1, true)
	ws := f.witnesses(t, []int{0, 1, 2})

	f.batch.Tx.Version = 2

	_, err := AssembleTxWitnesses(f.batch, ws)
	require.ErrorIs(t, err, ErrInvalidBatch)

	_, err = AssembleTxWitnesses(nil, ws)
	require.ErrorIs(t, err, ErrInvalidBatch)

	_, err = AssembleCancelWitnesses(nil, ws)
	require.ErrorIs(t, err, ErrInvalidBatch)
}

func TestAssembleFromDecodedRecordAndWireWitnesses(t *testing.T) {
	t.Parallel()

	f := newBatchFixture(t, 7, 4, 2, true)
	rng := rand.New(rand.NewPCG(12, 13))

	record, err := EncodeBatch(f.batch)
	require.NoError(t, err)

	// what the relayer sees: the record and the witness bytes of five validators, in any order
	received := make([]*BitcoinKeyWitness, 0, 10)

	for _, w := range f.witnesses(t, randomSubset(rng, 7, 5)) {
		raw, err := w.Encode()
		require.NoError(t, err)

		decoded, err := DecodeBitcoinKeyWitness(raw)
		require.NoError(t, err)

		received = append(received, decoded)
	}

	batch, err := DecodeBatch(record)
	require.NoError(t, err)

	b, err := AssembleTxWitnesses(batch, shuffled(rng, received))
	require.NoError(t, err)
	requireBatchValid(t, batch, b, nil)
	require.Equal(t, f.batch.TxHash(), b.TxHash())
}
