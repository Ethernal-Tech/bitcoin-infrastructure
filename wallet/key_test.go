package wallet

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Ethernal-Tech/cardano-infrastructure/secrets"
	"github.com/Ethernal-Tech/cardano-infrastructure/secrets/local"
	"github.com/stretchr/testify/require"
)

func TestNewKeyValidation(t *testing.T) {
	t.Parallel()

	order := "fffffffffffffffffffffffffffffffebaaedce6af48a03bbfd25e8cd0364141"

	for name, in := range map[string]string{
		"zero":          strings.Repeat("00", 32),
		"curve order":   order,
		"above order":   strings.Repeat("ff", 32),
		"too short":     strings.Repeat("11", 31),
		"too long":      strings.Repeat("11", 33),
		"not hex":       strings.Repeat("zz", 32),
		"empty":         "",
		"uppercase bad": "G" + strings.Repeat("1", 63),
	} {
		_, err := NewKeyFromHex(in)
		require.ErrorIs(t, err, ErrInvalidPrivateKey, name)
	}

	_, err := NewKeyFromHex("fffffffffffffffffffffffffffffffebaaedce6af48a03bbfd25e8cd036413f")
	require.NoError(t, err) // n-2 is below the curve order

	key, err := NewKeyFromHex(strings.Repeat("00", 31) + "03")
	require.NoError(t, err)
	require.Equal(t, "f9308a019258c31049344f85f89d5229b531c845836f99b08601f113bce036f9", key.PublicKey().String())
}

func TestKeyDoesNotLeakPrivateKey(t *testing.T) {
	t.Parallel()

	secret := strings.Repeat("ab", 32)

	key, err := NewKeyFromHex(secret)
	require.NoError(t, err)

	w := &Wallet{MultiSig: key, Fee: key}

	for _, out := range []string{
		fmt.Sprintf("%v", key), fmt.Sprintf("%+v", key), fmt.Sprintf("%#v", key),
		fmt.Sprintf("%v", *key), fmt.Sprintf("%+v", *key), fmt.Sprintf("%#v", *key),
		fmt.Sprintf("%v", w), fmt.Sprintf("%+v", w),
	} {
		require.NotContains(t, out, secret)
		require.NotContains(t, strings.ToLower(out), strings.ToLower(secret))
	}

	require.Contains(t, key.String(), key.PublicKey().String())
	require.Equal(t, secret, fmt.Sprintf("%x", key.ExportPrivateKey()))
}

func TestGenerateKeyIsRandom(t *testing.T) {
	t.Parallel()

	a, err := GenerateKey()
	require.NoError(t, err)

	b, err := GenerateKey()
	require.NoError(t, err)
	require.NotEqual(t, a.PublicKey(), b.PublicKey())
}

func TestParseXOnlyPubKey(t *testing.T) {
	t.Parallel()

	_, err := ParseXOnlyPubKey(make([]byte, 31))
	require.Error(t, err)

	_, err = ParseXOnlyPubKeyHex("zz")
	require.Error(t, err)

	_, err = ParseXOnlyPubKeyHex(strings.Repeat("00", 32))
	require.Error(t, err)

	key, err := ParseXOnlyPubKeyHex(NUMSPointHex)
	require.NoError(t, err)
	require.Equal(t, NUMSPointHex, key.String())
	require.Equal(t, key[:], key.Bytes())
}

func newLocalSecrets(t *testing.T) secrets.SecretsManager {
	t.Helper()

	mngr, err := local.SecretsManagerFactory(&secrets.SecretsManagerConfig{Path: t.TempDir()})
	require.NoError(t, err)
	require.NoError(t, mngr.Setup())

	return mngr
}

func TestWalletSecretsRoundTrip(t *testing.T) {
	t.Parallel()

	mngr := newLocalSecrets(t)

	_, err := LoadWallet(mngr, "bitcoin")
	require.Error(t, err)

	w, err := GenerateAndStoreWallet(mngr, "bitcoin", false)
	require.NoError(t, err)
	require.NotEqual(t, w.MultiSig.PublicKey(), w.Fee.PublicKey())

	loaded, err := LoadWallet(mngr, "bitcoin")
	require.NoError(t, err)
	require.Equal(t, w.MultiSig.PublicKey(), loaded.MultiSig.PublicKey())
	require.Equal(t, w.Fee.PublicKey(), loaded.Fee.PublicKey())
	require.Equal(t, w.MultiSig.ExportPrivateKey(), loaded.MultiSig.ExportPrivateKey())

	// existing wallet is kept unless regeneration is forced
	again, err := GenerateAndStoreWallet(mngr, "bitcoin", false)
	require.NoError(t, err)
	require.Equal(t, w.MultiSig.PublicKey(), again.MultiSig.PublicKey())

	forced, err := GenerateAndStoreWallet(mngr, "bitcoin", true)
	require.NoError(t, err)
	require.NotEqual(t, w.MultiSig.PublicKey(), forced.MultiSig.PublicKey())

	reloaded, err := LoadWallet(mngr, "bitcoin")
	require.NoError(t, err)
	require.Equal(t, forced.Fee.PublicKey(), reloaded.Fee.PublicKey())

	// chains do not share a wallet
	_, err = LoadWallet(mngr, "other")
	require.Error(t, err)

	_, err = GenerateAndStoreWallet(mngr, "", false)
	require.Error(t, err)
	require.Error(t, StoreWallet(mngr, "bitcoin", &Wallet{}))
}

func TestLoadWalletRejectsCorruptSecret(t *testing.T) {
	t.Parallel()

	mngr := newLocalSecrets(t)

	name, err := SecretName("bitcoin")
	require.NoError(t, err)

	for _, bad := range []string{`not json`, `{"multisig":"00","fee":"00"}`, `{}`} {
		require.NoError(t, mngr.SetSecret(name, []byte(bad)))

		_, err := LoadWallet(mngr, "bitcoin")
		require.Error(t, err, bad)

		require.NoError(t, mngr.RemoveSecret(name))
	}
}

func TestNewWallet(t *testing.T) {
	t.Parallel()

	a, b := testKey(t, 0), testKey(t, 1)

	w, err := NewWallet(a.ExportPrivateKey(), b.ExportPrivateKey())
	require.NoError(t, err)
	require.Equal(t, a.PublicKey(), w.MultiSig.PublicKey())
	require.Equal(t, b.PublicKey(), w.Fee.PublicKey())

	_, err = NewWallet(make([]byte, 32), b.ExportPrivateKey())
	require.Error(t, err)

	_, err = NewWallet(a.ExportPrivateKey(), nil)
	require.Error(t, err)

	gen, err := GenerateWallet()
	require.NoError(t, err)
	require.NotNil(t, gen.Fee)
}
