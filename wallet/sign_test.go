package wallet

import (
	"crypto/sha256"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// TestSignTapscriptRunsInScriptEngine signs a k-of-n spend with the wallet keys, assembles
// the witness and executes it in btcd's tapscript interpreter, an independent implementation
// of the sighash and the multi_a semantics.
func TestSignTapscriptRunsInScriptEngine(t *testing.T) {
	t.Parallel()

	for _, n := range []int{4, 7, 10, 20} {
		keys := testKeys(t, n)
		k := Threshold(n)

		script, err := NewMultiATaprootScript(pubKeys(keys), k)
		require.NoError(t, err)

		tx, prevouts := spendTx(script.PkScript(), 100_000)

		spend := func(signers []*Key) error {
			sigs := map[int][]byte{}

			for _, key := range signers {
				sig, err := key.SignTapscript(tx, prevouts, 0, script)
				require.NoError(t, err)
				require.Len(t, sig, SignatureSize)
				require.NoError(t, VerifyTapscriptSignature(key.PublicKey(), sig, tx, prevouts, 0, script))

				sigs[script.KeyIndex(key.PublicKey())] = sig
			}

			// assemble from the first k signatures regardless of how many signed
			for len(sigs) > k {
				for i := range sigs {
					delete(sigs, i)

					break
				}
			}

			witness, err := script.Witness(sigs)
			if err != nil {
				return err
			}

			signed := tx.Copy()
			signed.TxIn[0].Witness = witness

			fetcher := txscript.NewCannedPrevOutputFetcher(prevouts[0].PkScript, prevouts[0].Value)
			vm, err := txscript.NewEngine(prevouts[0].PkScript, signed, 0, txscript.StandardVerifyFlags,
				nil, txscript.NewTxSigHashes(signed, fetcher), prevouts[0].Value, fetcher)
			require.NoError(t, err)

			return vm.Execute()
		}

		require.NoError(t, spend(keys[:k]), "n=%d", n)
		require.NoError(t, spend(keys[n-k:]), "n=%d", n)

		// k-1 signatures are not enough: the interpreter rejects the (padded) witness
		sigs := map[int][]byte{}

		for _, key := range keys[:k-1] {
			sig, err := key.SignTapscript(tx, prevouts, 0, script)
			require.NoError(t, err)

			sigs[script.KeyIndex(key.PublicKey())] = sig
		}

		_, err = script.Witness(sigs)
		require.Error(t, err)

		sigs[script.KeyIndex(keys[k].PublicKey())] = make([]byte, SignatureSize)

		witness, err := script.Witness(sigs)
		require.NoError(t, err)

		signed := tx.Copy()
		signed.TxIn[0].Witness = witness

		fetcher := txscript.NewCannedPrevOutputFetcher(prevouts[0].PkScript, prevouts[0].Value)
		vm, err := txscript.NewEngine(prevouts[0].PkScript, signed, 0, txscript.StandardVerifyFlags,
			nil, txscript.NewTxSigHashes(signed, fetcher), prevouts[0].Value, fetcher)
		require.NoError(t, err)
		require.Error(t, vm.Execute())
	}
}

func TestSignTapscriptChecks(t *testing.T) {
	t.Parallel()

	keys := testKeys(t, 5)

	script, err := NewMultiATaprootScript(pubKeys(keys[:4]), 3)
	require.NoError(t, err)

	tx, prevouts := spendTx(script.PkScript(), 100_000)

	// a key outside the script
	_, err = keys[4].SignTapscript(tx, prevouts, 0, script)
	require.ErrorContains(t, err, "not part of the script")

	// an output of another script
	other, err := NewMultiATaprootScript(pubKeys(keys[1:5]), 3)
	require.NoError(t, err)

	_, err = keys[1].SignTapscript(tx, []*wire.TxOut{wire.NewTxOut(1, other.PkScript())}, 0, script)
	require.ErrorContains(t, err, "does not spend an output of the script")

	// structural errors
	_, err = keys[0].SignTapscript(tx, prevouts, 1, script)
	require.Error(t, err)

	_, err = keys[0].SignTapscript(tx, nil, 0, script)
	require.Error(t, err)

	_, err = keys[0].SignTapscript(nil, prevouts, 0, script)
	require.Error(t, err)

	_, err = keys[0].SignTapscript(tx, []*wire.TxOut{nil}, 0, script)
	require.Error(t, err)

	twice := tx.Copy()
	twice.AddTxIn(wire.NewTxIn(&twice.TxIn[0].PreviousOutPoint, nil, nil))

	_, err = keys[0].SignTapscript(twice, []*wire.TxOut{prevouts[0], prevouts[0]}, 0, script)
	require.ErrorContains(t, err, "twice")
}

// TestSigHashCommitsToEverything shows the digest changes with every committed field.
func TestSigHashCommitsToEverything(t *testing.T) {
	t.Parallel()

	script, err := NewBridgeMultiATaprootScript(pubKeys(testKeys(t, 4)))
	require.NoError(t, err)

	tx, prevouts := spendTx(script.PkScript(), 100_000)

	digest := func(tx *wire.MsgTx, prevouts []*wire.TxOut) [32]byte {
		hasher, err := NewSigHasher(tx, prevouts)
		require.NoError(t, err)

		got, err := hasher.SigHash(0, script)
		require.NoError(t, err)

		return got
	}

	base := digest(tx, prevouts)
	require.Equal(t, base, digest(tx, prevouts))

	changed := func(mutate func(*wire.MsgTx, []*wire.TxOut)) [32]byte {
		tx2 := tx.Copy()
		prev2 := []*wire.TxOut{wire.NewTxOut(prevouts[0].Value, prevouts[0].PkScript)}
		mutate(tx2, prev2)

		return digest(tx2, prev2)
	}

	for name, h := range map[string][32]byte{
		"prevout amount": changed(func(_ *wire.MsgTx, p []*wire.TxOut) { p[0].Value++ }),
		"output value":   changed(func(tx *wire.MsgTx, _ []*wire.TxOut) { tx.TxOut[0].Value-- }),
		"sequence":       changed(func(tx *wire.MsgTx, _ []*wire.TxOut) { tx.TxIn[0].Sequence = 5 }),
		"locktime":       changed(func(tx *wire.MsgTx, _ []*wire.TxOut) { tx.LockTime = 7 }),
		"version":        changed(func(tx *wire.MsgTx, _ []*wire.TxOut) { tx.Version = 3 }),
	} {
		require.NotEqual(t, base, h, name)
	}

	// a different leaf script gives a different digest, and so does a different spent script
	hasher, err := NewSigHasher(tx, prevouts)
	require.NoError(t, err)

	otherLeaf, err := hasher.leafSigHash(0, append(script.Leaf(), txscript.OP_NOP))
	require.NoError(t, err)
	require.NotEqual(t, base, otherLeaf)

	// a different spent scriptPubKey of another input changes the digest of the signed input
	tx2, prev2 := spendTx(script.PkScript(), 100_000)
	tx2.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&chainhash.Hash{7}, 0), nil, nil))

	prev2 = append(prev2, wire.NewTxOut(1, []byte{0x51}))

	withOne, err := NewSigHasher(tx2, prev2)
	require.NoError(t, err)

	first, err := withOne.SigHash(0, script)
	require.NoError(t, err)

	prev2[1] = wire.NewTxOut(1, []byte{0x52})

	withOther, err := NewSigHasher(tx2, prev2)
	require.NoError(t, err)

	second, err := withOther.SigHash(0, script)
	require.NoError(t, err)
	require.NotEqual(t, first, second)
}

// TestSigHasherSignsManyInputs uses one hasher for a transaction with several inputs.
func TestSigHasherSignsManyInputs(t *testing.T) {
	t.Parallel()

	keys := testKeys(t, 4)

	script, err := NewBridgeMultiATaprootScript(pubKeys(keys))
	require.NoError(t, err)

	tx, prevouts := spendTx(script.PkScript(), 100_000)
	tx.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&chainhash.Hash{9}, 0), nil, nil))

	prevouts = append(prevouts, wire.NewTxOut(50_000, script.PkScript()))

	hasher, err := NewSigHasher(tx, prevouts)
	require.NoError(t, err)

	sig0, err := hasher.Sign(keys[0], 0, script)
	require.NoError(t, err)

	sig1, err := hasher.Sign(keys[0], 1, script)
	require.NoError(t, err)

	require.NoError(t, hasher.Verify(keys[0].PublicKey(), sig0, 0, script))
	require.NoError(t, hasher.Verify(keys[0].PublicKey(), sig1, 1, script))
	require.Error(t, hasher.Verify(keys[0].PublicKey(), sig0, 1, script), "signature is bound to its input")

	_, err = hasher.Sign(keys[0], 2, script)
	require.Error(t, err)

	_, err = hasher.Sign(keys[0], -1, script)
	require.Error(t, err)
}

// TestNilInputsReturnErrors checks that nil and zero keys, scripts and wallets are errors.
func TestNilInputsReturnErrors(t *testing.T) {
	t.Parallel()

	keys := testKeys(t, 4)

	script, err := NewBridgeMultiATaprootScript(pubKeys(keys))
	require.NoError(t, err)

	tx, prevouts := spendTx(script.PkScript(), 100_000)

	for name, key := range map[string]*Key{"nil": nil, "zero": {}} {
		_, err := key.SignTapscript(tx, prevouts, 0, script)
		require.Error(t, err, name)

		_, err = key.SignPoP([]byte("msg"))
		require.Error(t, err, name)
	}

	_, err = keys[0].SignTapscript(tx, prevouts, 0, nil)
	require.Error(t, err)

	require.Error(t, VerifyTapscriptSignature(keys[0].PublicKey(), make([]byte, 64), tx, prevouts, 0, nil))

	hasher, err := NewSigHasher(tx, prevouts)
	require.NoError(t, err)
	require.Error(t, hasher.Verify(keys[0].PublicKey(), make([]byte, 64), 0, nil))

	_, err = NewSigHasher(nil, prevouts)
	require.Error(t, err)

	mngr := &fakeSecrets{}
	good := &Wallet{MultiSig: keys[0], Fee: keys[1]}

	for name, w := range map[string]*Wallet{
		"nil wallet": nil,
		"empty":      {},
		"no fee":     {MultiSig: keys[0]},
		"zero key":   {MultiSig: keys[0], Fee: &Key{}},
		"nil key":    {MultiSig: nil, Fee: keys[1]},
	} {
		require.Error(t, StoreWallet(mngr, "bitcoin", w), name)
	}

	require.Zero(t, mngr.sets)
	require.NoError(t, StoreWallet(newMemSecrets(), "bitcoin", good))
	require.Nil(t, (*Key)(nil).exportPrivateKey())
	require.Equal(t, XOnlyPubKey{}, (*Key)(nil).PublicKey())
}

// TestSignWithUnsortedValidatorOrder signs with keys whose validator order is not the sorted
// order the script uses, places each signature by KeyIndex and runs the spend in btcd's
// tapscript interpreter.
func TestSignWithUnsortedValidatorOrder(t *testing.T) {
	t.Parallel()

	keys := testKeys(t, 7) // validator order: the order of the derivation, not sorted

	script, err := NewBridgeMultiATaprootScript(pubKeys(keys))
	require.NoError(t, err)

	moved := 0

	for i, key := range keys {
		if script.KeyIndex(key.PublicKey()) != i {
			moved++
		}
	}

	require.Positive(t, moved, "test keys must not already be in sorted order")

	tx, prevouts := spendTx(script.PkScript(), 100_000)
	sigs := map[int][]byte{}

	// the last k validators sign, in validator order
	for _, key := range keys[len(keys)-script.K():] {
		sig, err := key.SignTapscript(tx, prevouts, 0, script)
		require.NoError(t, err)

		sigs[script.KeyIndex(key.PublicKey())] = sig
	}

	require.NoError(t, runScriptEngine(t, script, tx, prevouts, sigs))

	// the same signatures placed by validator position instead of sorted position fail
	wrong := map[int][]byte{}

	for i, key := range keys[len(keys)-script.K():] {
		sig, err := key.SignTapscript(tx, prevouts, 0, script)
		require.NoError(t, err)

		wrong[len(keys)-script.K()+i] = sig
	}

	require.Error(t, runScriptEngine(t, script, tx, prevouts, wrong))
}

func runScriptEngine(
	t *testing.T, script *MultiATaprootScript, tx *wire.MsgTx, prevouts []*wire.TxOut, sigs map[int][]byte,
) error {
	t.Helper()

	witness, err := script.Witness(sigs)
	require.NoError(t, err)

	signed := tx.Copy()
	signed.TxIn[0].Witness = witness

	fetcher := txscript.NewCannedPrevOutputFetcher(prevouts[0].PkScript, prevouts[0].Value)

	vm, err := txscript.NewEngine(prevouts[0].PkScript, signed, 0, txscript.StandardVerifyFlags,
		nil, txscript.NewTxSigHashes(signed, fetcher), prevouts[0].Value, fetcher)
	require.NoError(t, err)

	return vm.Execute()
}

// TestControlBlockCommitsToOutputKey verifies the control block with btcd's independent
// leaf-commitment check.
func TestControlBlockCommitsToOutputKey(t *testing.T) {
	t.Parallel()

	for _, n := range []int{1, 4, 20} {
		script, err := NewBridgeMultiATaprootScript(pubKeys(testKeys(t, n)))
		require.NoError(t, err)

		control, err := txscript.ParseControlBlock(script.ControlBlock())
		require.NoError(t, err)
		require.Equal(t, NUMSPointHex, hexOf(schnorr.SerializePubKey(control.InternalKey)))

		out := script.OutputKey()
		require.NoError(t, txscript.VerifyTaprootLeafCommitment(control, out[:], script.Leaf()))
	}
}

func TestPoP(t *testing.T) {
	t.Parallel()

	key := testKey(t, 0)
	msg := sha256.Sum256([]byte("Hello world of apex-bridge:validator"))

	sig, err := key.SignPoP(msg[:])
	require.NoError(t, err)
	require.Len(t, sig, SignatureSize)
	require.NoError(t, VerifyPoP(key.PublicKey(), msg[:], sig))

	// wrong message, wrong key, short signature, flipped bit
	other := sha256.Sum256([]byte("another"))
	require.ErrorIs(t, VerifyPoP(key.PublicKey(), other[:], sig), ErrInvalidSignature)
	require.Error(t, VerifyPoP(testKey(t, 1).PublicKey(), msg[:], sig))
	require.Error(t, VerifyPoP(key.PublicKey(), msg[:], sig[:63]))

	flipped := append([]byte{}, sig...)
	flipped[10] ^= 1
	require.Error(t, VerifyPoP(key.PublicKey(), msg[:], flipped))

	// domain separation: the PoP signature is not a signature over the plain message hash
	require.Error(t, verifyHash(key.PublicKey(), msg, sig))
	require.Error(t, verifyHash(key.PublicKey(), sha256.Sum256(msg[:]), sig))
}

func TestPoPHashIsBIP340TaggedHash(t *testing.T) {
	t.Parallel()

	msg := []byte("message")
	tag := sha256.Sum256([]byte("Skyline/BTC/PoP"))

	h := sha256.New()
	h.Write(tag[:])
	h.Write(tag[:])
	h.Write(msg)

	got := PoPHash(msg)
	require.Equal(t, h.Sum(nil), got[:])
	require.NotEqual(t, PoPHash(msg), PoPHash([]byte("messagf")))
}

// TestSigHasherIgnoresLaterChanges mutates the caller's transaction and prevouts after the
// hasher was built; the digests and signatures must still be those of the original.
func TestSigHasherIgnoresLaterChanges(t *testing.T) {
	t.Parallel()

	keys := testKeys(t, 4)

	script, err := NewBridgeMultiATaprootScript(pubKeys(keys))
	require.NoError(t, err)

	tx, prevouts := spendTx(script.PkScript(), 100_000)
	wantTxHash := tx.TxHash()

	reference, err := NewSigHasher(tx.Copy(), []*wire.TxOut{wire.NewTxOut(100_000, script.PkScript())})
	require.NoError(t, err)

	want, err := reference.SigHash(0, script)
	require.NoError(t, err)

	hasher, err := NewSigHasher(tx, prevouts)
	require.NoError(t, err)

	sig, err := hasher.Sign(keys[0], 0, script)
	require.NoError(t, err)

	tx.TxOut[0].Value--
	tx.TxIn[0].Sequence = 3
	tx.LockTime = 99
	tx.Version = 5
	prevouts[0].Value++
	prevouts[0].PkScript[3] ^= 0xff

	got, err := hasher.SigHash(0, script)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, wantTxHash, hasher.TxHash())
	require.NotEqual(t, wantTxHash, tx.TxHash())

	// the signature made before the change verifies against the original transaction only
	require.NoError(t, hasher.Verify(keys[0].PublicKey(), sig, 0, script))

	original, originalPrevouts := spendTx(script.PkScript(), 100_000)
	require.NoError(t, VerifyTapscriptSignature(keys[0].PublicKey(), sig, original, originalPrevouts, 0, script))
	require.Error(t, VerifyTapscriptSignature(keys[0].PublicKey(), sig, tx, prevouts, 0, script))
}
