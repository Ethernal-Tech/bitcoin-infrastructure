package wallet

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Ethernal-Tech/cardano-infrastructure/secrets"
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

// NewWallet imports a wallet from two 32-byte private keys.
func NewWallet(multiSigPrivateKey, feePrivateKey []byte) (*Wallet, error) {
	multiSig, err := NewKey(multiSigPrivateKey)
	if err != nil {
		return nil, fmt.Errorf("multisig key: %w", err)
	}

	fee, err := NewKey(feePrivateKey)
	if err != nil {
		return nil, fmt.Errorf("fee key: %w", err)
	}

	return &Wallet{MultiSig: multiSig, Fee: fee}, nil
}

// SecretName returns the secrets-manager name of the wallet of a chain. It uses the "other_"
// prefix, so the local manager keeps it under other/bitcoin_<chain>.key.
func SecretName(chain string) (string, error) {
	if chain == "" {
		return "", errors.New("chain name is empty")
	}

	return fmt.Sprintf("%sbitcoin_%s_key", secrets.OtherKeyLocalPrefix, chain), nil
}

// GenerateAndStoreWallet creates a wallet for the chain and stores it in the secrets manager.
// When one is already stored it is loaded and returned, unless forceRegenerate is set, which
// replaces it.
func GenerateAndStoreWallet(mngr secrets.SecretsManager, chain string, forceRegenerate bool) (*Wallet, error) {
	name, err := SecretName(chain)
	if err != nil {
		return nil, err
	}

	if mngr.HasSecret(name) {
		if !forceRegenerate {
			return LoadWallet(mngr, chain)
		}

		if err := mngr.RemoveSecret(name); err != nil {
			return nil, fmt.Errorf("remove existing wallet: %w", err)
		}
	}

	w, err := GenerateWallet()
	if err != nil {
		return nil, err
	}

	if err := StoreWallet(mngr, chain, w); err != nil {
		return nil, err
	}

	return w, nil
}

// StoreWallet writes the wallet to the secrets manager.
func StoreWallet(mngr secrets.SecretsManager, chain string, w *Wallet) error {
	name, err := SecretName(chain)
	if err != nil {
		return err
	}

	if w == nil || w.MultiSig == nil || w.Fee == nil {
		return errors.New("wallet needs both a multisig and a fee key")
	}

	multiSig, fee := w.MultiSig.ExportPrivateKey(), w.Fee.ExportPrivateKey()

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

	return &Wallet{MultiSig: multiSig, Fee: fee}, nil
}
