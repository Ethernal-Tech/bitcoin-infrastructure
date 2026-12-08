package wallet

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/Ethernal-Tech/cardano-infrastructure/secrets"
	"github.com/Ethernal-Tech/cardano-infrastructure/secrets/local"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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

	other, err := GenerateKey()
	require.NoError(t, err)

	w := &Wallet{MultiSig: key, Fee: other}

	for _, out := range []string{
		fmt.Sprintf("%v", key), fmt.Sprintf("%+v", key), fmt.Sprintf("%#v", key),
		fmt.Sprintf("%v", *key), fmt.Sprintf("%+v", *key), fmt.Sprintf("%#v", *key),
		fmt.Sprintf("%v", w), fmt.Sprintf("%+v", w),
	} {
		require.NotContains(t, out, secret)
		require.NotContains(t, strings.ToLower(out), strings.ToLower(secret))
	}

	require.Contains(t, key.String(), key.PublicKey().String())
	require.Equal(t, secret, fmt.Sprintf("%x", key.exportPrivateKey()))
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
	require.Equal(t, w.MultiSig.exportPrivateKey(), loaded.MultiSig.exportPrivateKey())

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

	w, err := NewWallet(a.exportPrivateKey(), b.exportPrivateKey())
	require.NoError(t, err)
	require.Equal(t, a.PublicKey(), w.MultiSig.PublicKey())
	require.Equal(t, b.PublicKey(), w.Fee.PublicKey())

	_, err = NewWallet(make([]byte, 32), b.exportPrivateKey())
	require.Error(t, err)

	_, err = NewWallet(a.exportPrivateKey(), nil)
	require.Error(t, err)

	gen, err := GenerateWallet()
	require.NoError(t, err)
	require.NotNil(t, gen.Fee)
}

// fakeSecrets is an in-memory SecretsManager that counts writes and can fail reads or drop
// writes.
type fakeSecrets struct {
	data        map[string][]byte
	getErr      error
	removeErr   error
	setFailures int
	dropNext    int
	dropWrites  bool
	sets        int
	removes     int
}

func newMemSecrets() *fakeSecrets {
	return &fakeSecrets{data: map[string][]byte{}}
}

func (f *fakeSecrets) Setup() error { return nil }

func (f *fakeSecrets) GetSecret(name string) ([]byte, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}

	v, ok := f.data[name]
	if !ok {
		return nil, secrets.ErrSecretNotFound
	}

	return append([]byte(nil), v...), nil
}

func (f *fakeSecrets) SetSecret(name string, value []byte) error {
	f.sets++

	if f.setFailures > 0 {
		f.setFailures--

		return errors.New("store unavailable")
	}

	if f.dropNext > 0 {
		f.dropNext--

		return nil
	}

	if !f.dropWrites {
		f.data[name] = append([]byte(nil), value...)
	}

	return nil
}

func (f *fakeSecrets) HasSecret(name string) bool {
	_, err := f.GetSecret(name)

	return err == nil
}

func (f *fakeSecrets) RemoveSecret(name string) error {
	f.removes++

	if f.removeErr != nil {
		return f.removeErr
	}

	delete(f.data, name)

	return nil
}

func TestGenerateAndStoreWalletNeverWritesAfterFailedRead(t *testing.T) {
	t.Parallel()

	for _, readErr := range []error{
		errors.New("vault is sealed"),
		fmt.Errorf("unable read secret from Vault, %w", errors.New("403 permission denied")),
		status.Error(codes.Unavailable, "timeout"),
		context.DeadlineExceeded,
	} {
		for _, force := range []bool{false, true} {
			mngr := newMemSecrets()
			mngr.getErr = readErr

			w, err := GenerateAndStoreWallet(mngr, "bitcoin", force)
			require.ErrorIs(t, err, readErr)
			require.Nil(t, w)
			require.Zero(t, mngr.sets, "no write after a failed read")
			require.Zero(t, mngr.removes)
		}
	}
}

func TestGenerateAndStoreWalletTreatsNotFoundAsAbsent(t *testing.T) {
	t.Parallel()

	for _, missing := range []error{
		secrets.ErrSecretNotFound,
		fmt.Errorf("unable to read secret from disk, %w", os.ErrNotExist),
		fmt.Errorf("could not fetch secret from GCP secret manager: %w", status.Error(codes.NotFound, "no such secret")),
	} {
		mngr := newMemSecrets()
		mngr.getErr = missing

		// the fake reports the secret missing on every read, so the write cannot be read back
		_, err := GenerateAndStoreWallet(mngr, "bitcoin", false)
		require.Error(t, err)
		require.Equal(t, 1, mngr.sets, "a missing secret is written once")
	}
}

func TestStoreWalletDetectsDroppedWrite(t *testing.T) {
	t.Parallel()

	mngr := newMemSecrets()
	mngr.dropWrites = true

	_, err := GenerateAndStoreWallet(mngr, "bitcoin", false)
	require.ErrorContains(t, err, "verify stored wallet")
}

func TestForceRegenerateKeepsOldKeyWhenRemoveFails(t *testing.T) {
	t.Parallel()

	mngr := newMemSecrets()

	old, err := GenerateAndStoreWallet(mngr, "bitcoin", false)
	require.NoError(t, err)

	mngr.removeErr = errors.New("remove denied")

	_, err = GenerateAndStoreWallet(mngr, "bitcoin", true)
	require.Error(t, err)

	kept, err := LoadWallet(mngr, "bitcoin")
	require.NoError(t, err)
	require.Equal(t, old.MultiSig.PublicKey(), kept.MultiSig.PublicKey())
}

func TestSecretNameValidation(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{
		"", "/", "a/b", "../x", "..", "a..b", "x_key", "_key", "UPPER", "a b", "a.b", "-é",
		strings.Repeat("a", 33),
	} {
		_, err := SecretName(bad)
		require.Error(t, err, "%q", bad)
	}

	for _, good := range []string{"a", "bitcoin", "prime-1", strings.Repeat("9", 32)} {
		name, err := SecretName(good)
		require.NoError(t, err)
		require.Equal(t, "other_bitcoin_"+good+"_key", name)
	}
}

func TestWalletKeysMustDiffer(t *testing.T) {
	t.Parallel()

	key := testKey(t, 0)
	priv := key.exportPrivateKey()

	_, err := NewWallet(priv, priv)
	require.ErrorContains(t, err, "must differ")

	same := &Wallet{MultiSig: key, Fee: key}
	require.ErrorContains(t, StoreWallet(newMemSecrets(), "bitcoin", same), "must differ")

	// a stored wallet that holds one key twice does not load
	mngr := newMemSecrets()
	name, err := SecretName("bitcoin")
	require.NoError(t, err)

	mngr.data[name] = []byte(fmt.Sprintf(`{"multisig":"%x","fee":"%x"}`, priv, priv))

	_, err = LoadWallet(mngr, "bitcoin")
	require.ErrorContains(t, err, "must differ")
}

func TestForceRegenerateRestoresOldWalletWhenStoreFails(t *testing.T) {
	t.Parallel()

	mngr := newMemSecrets()

	old, err := GenerateAndStoreWallet(mngr, "bitcoin", false)
	require.NoError(t, err)

	// the write of the new wallet fails after the old secret was removed; the restore works
	mngr.setFailures = 1

	_, err = GenerateAndStoreWallet(mngr, "bitcoin", true)
	require.ErrorContains(t, err, "store unavailable")
	require.ErrorContains(t, err, "restored")

	kept, err := LoadWallet(mngr, "bitcoin")
	require.NoError(t, err)
	require.Equal(t, old.MultiSig.PublicKey(), kept.MultiSig.PublicKey())
	require.Equal(t, old.Fee.PublicKey(), kept.Fee.PublicKey())

	// a read-back mismatch (dropped write) restores it as well
	mngr.dropNext = 1

	_, err = GenerateAndStoreWallet(mngr, "bitcoin", true)
	require.ErrorContains(t, err, "restored")

	kept, err = LoadWallet(mngr, "bitcoin")
	require.NoError(t, err)
	require.Equal(t, old.MultiSig.PublicKey(), kept.MultiSig.PublicKey())

	// when the restore fails too, both errors are reported
	mngr.setFailures = 2

	_, err = GenerateAndStoreWallet(mngr, "bitcoin", true)
	require.ErrorContains(t, err, "restoring the previous wallet failed")
}

func TestSecretMissingClassification(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		err     error
		missing bool
	}{
		"sentinel":          {secrets.ErrSecretNotFound, true},
		"wrapped sentinel":  {fmt.Errorf("x: %w", secrets.ErrSecretNotFound), true},
		"wrapped not exist": {fmt.Errorf("unable to read secret from disk: %w", os.ErrNotExist), true},
		"grpc not found":    {fmt.Errorf("gcp: %w", status.Error(codes.NotFound, "no secret")), true},
		"grpc unavailable":  {fmt.Errorf("gcp: %w", status.Error(codes.Unavailable, "down")), false},
		"grpc denied":       {status.Error(codes.PermissionDenied, "denied"), false},
		"plain error":       {errors.New("boom"), false},
		"permission":        {fmt.Errorf("read: %w", os.ErrPermission), false},
	} {
		require.Equal(t, tc.missing, secretMissing(tc.err), name)
	}
}
