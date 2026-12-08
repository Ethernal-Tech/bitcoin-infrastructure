package wallet

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
)

const (
	// PrivateKeySize is the size in bytes of a secp256k1 private key.
	PrivateKeySize = 32
	// XOnlyPubKeySize is the size in bytes of a BIP340 x-only public key.
	XOnlyPubKeySize = 32
	// SignatureSize is the size in bytes of a BIP340 signature (SIGHASH_DEFAULT adds no byte).
	SignatureSize = 64
)

// ErrInvalidPrivateKey is returned for private keys that are not a scalar in [1, n-1].
var ErrInvalidPrivateKey = errors.New("invalid private key")

var errNoKey = errors.New("nil or empty key")

// XOnlyPubKey is a BIP340 x-only public key: the 32-byte X coordinate of a secp256k1 point
// with an even Y.
type XOnlyPubKey [XOnlyPubKeySize]byte

// ParseXOnlyPubKey converts 32 bytes to an XOnlyPubKey and checks that they are on the curve.
func ParseXOnlyPubKey(b []byte) (XOnlyPubKey, error) {
	var key XOnlyPubKey

	if len(b) != XOnlyPubKeySize {
		return key, fmt.Errorf("x-only public key must be %d bytes, got %d", XOnlyPubKeySize, len(b))
	}

	if _, err := schnorr.ParsePubKey(b); err != nil {
		return key, fmt.Errorf("invalid x-only public key: %w", err)
	}

	copy(key[:], b)

	return key, nil
}

// ParseXOnlyPubKeyHex is ParseXOnlyPubKey for a hex string.
func ParseXOnlyPubKeyHex(s string) (XOnlyPubKey, error) {
	b, err := hex.DecodeString(s)
	if err != nil {
		return XOnlyPubKey{}, fmt.Errorf("invalid x-only public key hex: %w", err)
	}

	return ParseXOnlyPubKey(b)
}

// Bytes returns a copy of the key as a slice.
func (k XOnlyPubKey) Bytes() []byte {
	return append([]byte(nil), k[:]...)
}

// String returns the key in lowercase hex.
func (k XOnlyPubKey) String() string {
	return hex.EncodeToString(k[:])
}

func (k XOnlyPubKey) parse() (*btcec.PublicKey, error) {
	pub, err := schnorr.ParsePubKey(k[:])
	if err != nil {
		return nil, fmt.Errorf("invalid x-only public key: %w", err)
	}

	return pub, nil
}

// Key is a BIP340 secp256k1 key pair. The private key is never exposed by a getter, String or
// formatting verb, so it does not end up in logs; Key has no signing method for arbitrary
// 32-byte digests (see SignTapscript and SignPoP).
type Key struct {
	priv *btcec.PrivateKey
	pub  XOnlyPubKey
}

// GenerateKey creates a key from the operating system's secure random source.
func GenerateKey() (*Key, error) {
	priv, err := btcec.NewPrivateKey()
	if err != nil {
		return nil, fmt.Errorf("generate private key: %w", err)
	}

	return newKey(priv), nil
}

// NewKey imports a 32-byte private key. It rejects zero and values >= the curve order.
func NewKey(privateKey []byte) (*Key, error) {
	if len(privateKey) != PrivateKeySize {
		return nil, fmt.Errorf("%w: must be %d bytes, got %d", ErrInvalidPrivateKey, PrivateKeySize, len(privateKey))
	}

	var scalar btcec.ModNScalar

	if overflow := scalar.SetByteSlice(privateKey); overflow || scalar.IsZero() {
		return nil, fmt.Errorf("%w: out of range", ErrInvalidPrivateKey)
	}

	scalar.Zero()

	priv, _ := btcec.PrivKeyFromBytes(privateKey)

	return newKey(priv), nil
}

// NewKeyFromHex imports a private key given as 64 hex characters.
func NewKeyFromHex(s string) (*Key, error) {
	b, err := hex.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("%w: not hex", ErrInvalidPrivateKey)
	}

	defer clear(b)

	return NewKey(b)
}

func newKey(priv *btcec.PrivateKey) *Key {
	k := &Key{priv: priv}

	copy(k.pub[:], schnorr.SerializePubKey(priv.PubKey()))

	return k
}

// PublicKey returns the x-only public key.
func (k *Key) PublicKey() XOnlyPubKey {
	if k == nil {
		return XOnlyPubKey{}
	}

	return k.pub
}

// valid reports whether k holds a private key; the zero Key and a nil *Key do not.
func (k *Key) valid() bool {
	return k != nil && k.priv != nil
}

// exportPrivateKey returns the 32-byte private key for storage in a secrets manager, or nil
// for a key without one. It stays unexported: keys come in through NewKey and leave only
// through StoreWallet.
func (k *Key) exportPrivateKey() []byte {
	if !k.valid() {
		return nil
	}

	return k.priv.Serialize()
}

// String shows only the public key.
func (k *Key) String() string {
	if k == nil {
		return "wallet.Key(nil)"
	}

	return "wallet.Key(pub=" + k.pub.String() + ")"
}

// GoString keeps %#v from printing the private key.
func (k *Key) GoString() string {
	return k.String()
}

// signHash signs a 32-byte digest with BIP340 and the given 32 bytes of auxiliary randomness.
// It stays unexported: callers outside the package can only sign digests the wallet built.
func (k *Key) signHash(hash [32]byte, aux [32]byte) ([]byte, error) {
	if !k.valid() {
		return nil, errNoKey
	}

	sig, err := schnorr.Sign(k.priv, hash[:], schnorr.CustomNonce(aux))
	if err != nil {
		return nil, fmt.Errorf("schnorr sign: %w", err)
	}

	return sig.Serialize(), nil
}

// signHashRandom is signHash with fresh aux_rand from the system random source.
func (k *Key) signHashRandom(hash [32]byte) ([]byte, error) {
	if !k.valid() {
		return nil, errNoKey
	}

	var aux [32]byte

	if _, err := rand.Read(aux[:]); err != nil {
		return nil, fmt.Errorf("read randomness: %w", err)
	}

	return k.signHash(hash, aux)
}

// verifyHash checks a BIP340 signature over a 32-byte digest.
func verifyHash(pub XOnlyPubKey, hash [32]byte, sig []byte) error {
	if len(sig) != SignatureSize {
		return fmt.Errorf("signature must be %d bytes, got %d", SignatureSize, len(sig))
	}

	pk, err := pub.parse()
	if err != nil {
		return err
	}

	parsed, err := schnorr.ParseSignature(sig)
	if err != nil {
		return fmt.Errorf("invalid signature: %w", err)
	}

	if !parsed.Verify(hash[:], pk) {
		return ErrInvalidSignature
	}

	return nil
}

// ErrInvalidSignature is returned when a signature does not verify.
var ErrInvalidSignature = errors.New("invalid signature")
