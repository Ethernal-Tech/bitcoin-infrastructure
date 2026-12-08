package wallet

import (
	"bytes"
	"encoding/csv"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestBIP340Vectors runs the official BIP340 test vectors (testdata/bip340-test-vectors.csv)
// against the key, signing and verification code. Vectors 15 to 18 use messages that are not
// 32 bytes long; the wallet only ever signs 32-byte digests, so they do not apply.
func TestBIP340Vectors(t *testing.T) {
	t.Parallel()

	data, err := os.ReadFile("testdata/bip340-test-vectors.csv")
	require.NoError(t, err)

	rows, err := csv.NewReader(bytes.NewReader(data)).ReadAll()
	require.NoError(t, err)
	require.Len(t, rows, 20)

	var ran, skipped int

	for _, row := range rows[1:] {
		secret, pub, aux, msg := strings.ToLower(row[1]), row[2], row[3], row[4]
		sig, wantValid := mustHex(t, row[5]), row[6] == "TRUE"

		if len(msg) != 64 {
			skipped++

			continue
		}

		ran++

		var digest, auxRand [32]byte

		copy(digest[:], mustHex(t, msg))

		t.Run("index "+row[0], func(t *testing.T) {
			t.Parallel()

			if secret != "" {
				key, err := NewKey(mustHex(t, secret))
				require.NoError(t, err)
				require.Equal(t, strings.ToLower(pub), key.PublicKey().String())

				copy(auxRand[:], mustHex(t, aux))

				got, err := key.signHash(digest, auxRand)
				require.NoError(t, err)
				require.Equal(t, sig, got)
			}

			pubKey, err := ParseXOnlyPubKeyHex(pub)
			if err == nil {
				err = verifyHash(pubKey, digest, sig)
			}

			if wantValid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}

	require.Equal(t, 4, skipped)
	require.Equal(t, 15, ran)
}
