package wallet

import (
	"crypto/sha256"
	"testing"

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

	script, err := NewMultiATaprootScript(pubKeys(testKeys(t, 4)), 3)
	require.NoError(t, err)

	tx, prevouts := spendTx(script.PkScript(), 100_000)

	base, err := TapscriptSigHash(tx, prevouts, 0, script.Leaf())
	require.NoError(t, err)

	again, err := TapscriptSigHash(tx, prevouts, 0, script.Leaf())
	require.NoError(t, err)
	require.Equal(t, base, again)

	changed := func(mutate func(*wire.MsgTx, []*wire.TxOut)) [32]byte {
		tx2 := tx.Copy()
		prev2 := []*wire.TxOut{wire.NewTxOut(prevouts[0].Value, prevouts[0].PkScript)}
		mutate(tx2, prev2)

		got, err := TapscriptSigHash(tx2, prev2, 0, script.Leaf())
		require.NoError(t, err)

		return got
	}

	for name, h := range map[string][32]byte{
		"prevout amount": changed(func(_ *wire.MsgTx, p []*wire.TxOut) { p[0].Value++ }),
		"prevout script": changed(func(_ *wire.MsgTx, p []*wire.TxOut) {
			p[0].PkScript = append([]byte{}, p[0].PkScript...)
			p[0].PkScript[5]++
		}),
		"output value": changed(func(tx *wire.MsgTx, _ []*wire.TxOut) { tx.TxOut[0].Value-- }),
		"sequence":     changed(func(tx *wire.MsgTx, _ []*wire.TxOut) { tx.TxIn[0].Sequence = 5 }),
		"locktime":     changed(func(tx *wire.MsgTx, _ []*wire.TxOut) { tx.LockTime = 7 }),
		"version":      changed(func(tx *wire.MsgTx, _ []*wire.TxOut) { tx.Version = 3 }),
	} {
		require.NotEqual(t, base, h, name)
	}

	// a different leaf script gives a different digest
	otherLeaf, err := TapscriptSigHash(tx, prevouts, 0, append(script.Leaf(), txscript.OP_NOP))
	require.NoError(t, err)
	require.NotEqual(t, base, otherLeaf)

	// the leaf hash goes into the digest, so it differs from the key-path digest
	keyPath, err := sigHash(tx, prevouts, 0, txscript.SigHashDefault, nil)
	require.NoError(t, err)
	require.NotEqual(t, base, keyPath)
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
