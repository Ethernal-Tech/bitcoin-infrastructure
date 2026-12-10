package wallet

import (
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

func TestValidateRejectsNullPreviousOutpoint(t *testing.T) {
	t.Parallel()

	null := wire.OutPoint{Hash: chainhash.Hash{}, Index: 0xffffffff}

	for name, mutate := range map[string]func(b *Batch){
		"b": func(b *Batch) { b.Tx.TxIn[0].PreviousOutPoint = null },
		"cancel_b": func(b *Batch) {
			// cancel_b must repeat b's fee outpoint, so b carries the null outpoint too
			b.Tx.TxIn[b.feeInputIndexes()[0]].PreviousOutPoint = null
			b.Cancel.TxIn[0].PreviousOutPoint = null
		},
	} {
		f := newBatchFixture(t, 4, 2, 1, true)
		mutate(f.batch)

		err := f.batch.Validate()
		require.ErrorIs(t, err, ErrInvalidBatch, name)
		require.ErrorContains(t, err, "null previous outpoint", name)

		_, err = EncodeBatch(f.batch)
		require.ErrorIs(t, err, ErrInvalidBatch, name)
	}

	// a zero hash with another index, and the all-ones index with another hash, are fine
	f := newBatchFixture(t, 4, 2, 1, true)
	f.batch.Tx.TxIn[0].PreviousOutPoint = wire.OutPoint{Index: 0xffffffff, Hash: chainhash.Hash{1}}
	f.batch.Tx.TxIn[2].PreviousOutPoint = wire.OutPoint{Index: 7}
	require.NoError(t, f.batch.Validate())
}

// DecodeBatch must reject a record that carries a null outpoint. The record is built by
// patching the bytes of a valid one, since EncodeBatch refuses to write it.
func TestDecodeBatchRejectsNullPreviousOutpoint(t *testing.T) {
	t.Parallel()

	record, _ := baseRecord(t)

	// version byte, 4-byte tx version, 1-byte input count, then the outpoint of input 0
	at := 1 + 4 + 1

	for i := range 32 {
		record[at+i] = 0
	}

	for i := range 4 {
		record[at+32+i] = 0xff
	}

	_, err := DecodeBatch(record)
	require.ErrorIs(t, err, ErrInvalidBatch)
	require.ErrorContains(t, err, "null previous outpoint")
}

func TestEncodeWitnessRejectsKeysTheDecoderRejects(t *testing.T) {
	t.Parallel()

	good := testKey(t, 1).PublicKey()
	sig := []InputSignature{{InputIndex: 3}}

	for name, key := range map[string]XOnlyPubKey{
		"zero key": {},
		"off the curve": {0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
			0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
	} {
		_, err := (&BitcoinKeyWitness{PubKey: key, Signatures: sig}).Encode()
		require.ErrorIs(t, err, ErrInvalidWitness, name)
	}

	raw, err := (&BitcoinKeyWitness{PubKey: good, Signatures: sig}).Encode()
	require.NoError(t, err)

	_, err = DecodeBitcoinKeyWitness(raw)
	require.NoError(t, err)
}
