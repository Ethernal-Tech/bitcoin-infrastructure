package wallet

import (
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"
)

func fuzzSeeds(f *testing.F) (records, witnesses [][]byte) {
	f.Helper()

	for _, v := range loadBatchVectors(f).Valid {
		record, err := hex.DecodeString(v.RecordHex)
		require.NoError(f, err)

		records = append(records, record)

		for _, w := range v.Witnesses {
			raw, err := hex.DecodeString(w.Hex)
			require.NoError(f, err)

			witnesses = append(witnesses, raw)
		}
	}

	for _, c := range loadBatchVectors(f).Invalid {
		record, err := hex.DecodeString(c.RecordHex)
		require.NoError(f, err)

		records = append(records, record)
	}

	return records, witnesses
}

// FuzzDecodeBatch: DecodeBatch never panics; whatever it accepts is canonical, meaning that
// EncodeBatch gives back the same bytes, and passes Validate.
func FuzzDecodeBatch(f *testing.F) {
	records, _ := fuzzSeeds(f)

	for _, r := range records {
		f.Add(r)
		f.Add(r[:len(r)/2])
		f.Add(append(append([]byte{}, r...), 0))
	}

	withRunes, err := EncodeBatch(newRunesFixture(f).batch)
	require.NoError(f, err)

	f.Add(withRunes)
	f.Add(withRunes[:len(withRunes)/2])

	f.Add([]byte{})
	f.Add([]byte{BatchRecordVersion})
	f.Add([]byte{BatchRecordVersion, 3, 0, 0, 0, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff})

	f.Fuzz(func(t *testing.T, data []byte) {
		batch, err := DecodeBatch(data)
		if err != nil {
			require.ErrorIs(t, err, ErrInvalidBatch)

			return
		}

		require.NoError(t, batch.Validate())

		again, err := EncodeBatch(batch)
		require.NoError(t, err)
		require.Equal(t, data, again)
	})
}

// FuzzDecodeBitcoinKeyWitness: the decoder never panics and accepts only canonical encodings.
func FuzzDecodeBitcoinKeyWitness(f *testing.F) {
	_, witnesses := fuzzSeeds(f)

	for _, w := range witnesses {
		f.Add(w)
		f.Add(w[:len(w)-1])
		f.Add(append(append([]byte{}, w...), 0))
	}

	f.Add([]byte{})
	f.Add(make([]byte, 33))

	f.Fuzz(func(t *testing.T, data []byte) {
		w, err := DecodeBitcoinKeyWitness(data)
		if err != nil {
			require.ErrorIs(t, err, ErrInvalidWitness)

			return
		}

		require.LessOrEqual(t, len(w.Signatures), MaxWitnessSignatures)

		again, err := w.Encode()
		require.NoError(t, err)
		require.Equal(t, data, again)
	})
}

// FuzzVerifyBatchWitness: the precompile's entry point never panics on any pair of inputs.
func FuzzVerifyBatchWitness(f *testing.F) {
	for _, v := range loadBatchVectors(f).Valid {
		record, err := hex.DecodeString(v.RecordHex)
		require.NoError(f, err)

		for _, w := range v.Witnesses {
			witness, err := hex.DecodeString(w.Hex)
			require.NoError(f, err)

			f.Add(record, witness, witness[:XOnlyPubKeySize])
		}
	}

	f.Fuzz(func(t *testing.T, record, witness, key []byte) {
		registered, err := ParseXOnlyPubKey(key)
		if err != nil {
			registered = XOnlyPubKey{}
		}

		_ = VerifyBatchWitness(record, witness, registered)
	})
}
