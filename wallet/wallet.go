package wallet

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"

	"github.com/Ethernal-Tech/cardano-infrastructure/secrets"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Wallet is the key pair of one validator for one Bitcoin chain, mirroring the Cardano batcher
// wallet: MultiSig controls the bridging address, Fee controls the fee address.
type Wallet struct {
	MultiSig *Key
	Fee      *Key
}

// storedWallet is the JSON form kept in the secrets manager.
type storedWallet struct {
	MultiSig string `json:"multisig"`
	Fee      string `json:"fee"`
}

// GenerateWallet creates a wallet with two fresh keys.
func GenerateWallet() (*Wallet, error) {
	multiSig, err := GenerateKey()
	if err != nil {
		return nil, fmt.Errorf("generate multisig key: %w", err)
	}

	fee, err := GenerateKey()
	if err != nil {
		return nil, fmt.Errorf("generate fee key: %w", err)
	}

	return &Wallet{MultiSig: multiSig, Fee: fee}, nil
}

// NewWallet imports a wallet from two 32-byte private keys. The keys must differ.
func NewWallet(multiSigPrivateKey, feePrivateKey []byte) (*Wallet, error) {
	multiSig, err := NewKey(multiSigPrivateKey)
	if err != nil {
		return nil, fmt.Errorf("multisig key: %w", err)
	}

	fee, err := NewKey(feePrivateKey)
	if err != nil {
		return nil, fmt.Errorf("fee key: %w", err)
	}

	w := &Wallet{MultiSig: multiSig, Fee: fee}

	if err := w.validate(); err != nil {
		return nil, err
	}

	return w, nil
}

// validate checks that both keys are present and that they differ: one key for both roles
// would let the bridging key control the fee address.
func (w *Wallet) validate() error {
	if w == nil || !w.MultiSig.valid() || !w.Fee.valid() {
		return errors.New("wallet needs both a multisig and a fee key")
	}

	if w.MultiSig.PublicKey() == w.Fee.PublicKey() {
		return errors.New("multisig and fee keys must differ")
	}

	return nil
}

// chainNamePattern is the set of chain names SecretName accepts. It keeps the name free of
// path separators, dots and underscores, which the local secrets manager maps to file names.
var chainNamePattern = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)

// SecretName returns the secrets-manager name of the wallet of a chain. The chain must match
// ^[a-z0-9-]{1,32}$. The name uses the "other_" prefix, so the local manager keeps it under
// other/bitcoin_<chain>.key.
func SecretName(chain string) (string, error) {
	if !chainNamePattern.MatchString(chain) {
		return "", fmt.Errorf("invalid chain name %q: must match %s", chain, chainNamePattern)
	}

	return fmt.Sprintf("%sbitcoin_%s_key", secrets.OtherKeyLocalPrefix, chain), nil
}

// secretMissing reports whether a GetSecret error means that the secret does not exist, as
// opposed to a read that failed. The sentinel secrets.ErrSecretNotFound covers Vault and the
// local manager's unknown names; the local manager returns the wrapped os.ErrNotExist for a
// missing file and GCP a gRPC NotFound status.
//
// Limits of the backends (cardano-infrastructure secrets):
//   - AWS SSM returns the sentinel for every read error, so a transport error or a denied
//     read looks like a missing secret. Its SetSecret uses Overwrite: false, so such a
//     masked error cannot replace an existing key there.
//   - Vault returns the sentinel for a stored object without data, so a malformed object
//     reads as missing, and its SetSecret overwrites an existing secret. Only a read error
//     other than the sentinel is safe on Vault.
func secretMissing(err error) bool {
	if errors.Is(err, secrets.ErrSecretNotFound) || errors.Is(err, os.ErrNotExist) {
		return true
	}

	st, ok := status.FromError(err)

	return ok && st.Code() == codes.NotFound
}

// GenerateAndStoreWallet creates a wallet for the chain and stores it in the secrets manager.
// When one is already stored it is loaded and returned, unless forceRegenerate is set.
//
// Only a secret that is reported as missing counts as absent; any other read error is
// returned and nothing is written, so an unreachable or sealed store never leads to an
// overwrite of the custody keys (see secretMissing for the AWS and Vault limits). After the
// write the wallet is read back and its public keys compared, so a store that silently drops
// the write is an error.
//
// forceRegenerate replaces the keys. Rotate the old keys out of the validator set (and move
// the funds of their addresses) before using it. The new wallet is generated first and the
// old secret is kept in memory until the new one is stored and verified; when the store or
// the read-back fails, the old secret is written back and both errors are returned. If that
// restore fails too, the error says so and the old keys exist only in the operator's backup.
func GenerateAndStoreWallet(mngr secrets.SecretsManager, chain string, forceRegenerate bool) (*Wallet, error) {
	name, err := SecretName(chain)
	if err != nil {
		return nil, err
	}

	old, err := mngr.GetSecret(name)

	exists := err == nil

	defer clear(old)

	if !exists && !secretMissing(err) {
		return nil, fmt.Errorf("read wallet secret: %w", err)
	}

	if exists && !forceRegenerate {
		return LoadWallet(mngr, chain)
	}

	w, err := GenerateWallet()
	if err != nil {
		return nil, err
	}

	if !exists {
		if err := StoreWallet(mngr, chain, w); err != nil {
			return nil, err
		}

		return w, nil
	}

	if err := mngr.RemoveSecret(name); err != nil {
		return nil, fmt.Errorf("remove existing wallet: %w", err)
	}

	if err := StoreWallet(mngr, chain, w); err != nil {
		return nil, restoreSecret(mngr, name, old, err)
	}

	return w, nil
}

// restoreSecret writes the previous secret back after a failed replacement and returns the
// replacement error together with the outcome of the restore.
func restoreSecret(mngr secrets.SecretsManager, name string, old []byte, storeErr error) error {
	// the failed store may have left a partial secret; some managers refuse to overwrite
	_ = mngr.RemoveSecret(name)

	if err := mngr.SetSecret(name, old); err != nil {
		return fmt.Errorf("%w; restoring the previous wallet failed too: %w", storeErr, err)
	}

	return fmt.Errorf("%w; the previous wallet was restored", storeErr)
}

// StoreWallet writes the wallet to the secrets manager and reads it back to check that it was
// stored. It does not look for an existing wallet: some managers overwrite, so use
// GenerateAndStoreWallet unless you know the name is free.
func StoreWallet(mngr secrets.SecretsManager, chain string, w *Wallet) error {
	name, err := SecretName(chain)
	if err != nil {
		return err
	}

	if err := w.validate(); err != nil {
		return err
	}

	multiSig, fee := w.MultiSig.exportPrivateKey(), w.Fee.exportPrivateKey()

	defer clear(multiSig)
	defer clear(fee)

	data, err := json.Marshal(storedWallet{
		MultiSig: hex.EncodeToString(multiSig),
		Fee:      hex.EncodeToString(fee),
	})
	if err != nil {
		return fmt.Errorf("marshal wallet: %w", err)
	}

	defer clear(data)

	if err := mngr.SetSecret(name, data); err != nil {
		return fmt.Errorf("store wallet: %w", err)
	}

	stored, err := LoadWallet(mngr, chain)
	if err != nil {
		return fmt.Errorf("verify stored wallet: %w", err)
	}

	if stored.MultiSig.PublicKey() != w.MultiSig.PublicKey() || stored.Fee.PublicKey() != w.Fee.PublicKey() {
		return errors.New("verify stored wallet: stored keys differ from the wallet")
	}

	return nil
}

// LoadWallet reads the wallet of the chain from the secrets manager.
func LoadWallet(mngr secrets.SecretsManager, chain string) (*Wallet, error) {
	name, err := SecretName(chain)
	if err != nil {
		return nil, err
	}

	data, err := mngr.GetSecret(name)
	if err != nil {
		return nil, fmt.Errorf("load wallet: %w", err)
	}

	defer clear(data)

	var stored storedWallet

	if err := json.Unmarshal(data, &stored); err != nil {
		return nil, fmt.Errorf("decode wallet: %w", err)
	}

	multiSig, err := NewKeyFromHex(stored.MultiSig)
	if err != nil {
		return nil, fmt.Errorf("decode multisig key: %w", err)
	}

	fee, err := NewKeyFromHex(stored.Fee)
	if err != nil {
		return nil, fmt.Errorf("decode fee key: %w", err)
	}

	w := &Wallet{MultiSig: multiSig, Fee: fee}

	if err := w.validate(); err != nil {
		return nil, fmt.Errorf("decode wallet: %w", err)
	}

	return w, nil
}
