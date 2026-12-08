package wallet

import (
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// PoPTag is the BIP340 tag that separates proof-of-possession hashes from transaction
// sighashes, so a PoP signature is never valid for a spend and the other way round.
const PoPTag = "Skyline/BTC/PoP"

// SignTapscript signs input inputIndex of tx, which spends an output of script through its
// single leaf, with SIGHASH_DEFAULT. It is NewSigHasher(tx, prevouts) followed by Sign; use a
// SigHasher directly to sign several inputs of one transaction.
func (k *Key) SignTapscript(
	tx *wire.MsgTx, prevouts []*wire.TxOut, inputIndex int, script *MultiATaprootScript,
) ([]byte, error) {
	hasher, err := NewSigHasher(tx, prevouts)
	if err != nil {
		return nil, err
	}

	return hasher.Sign(k, inputIndex, script)
}

// VerifyTapscriptSignature checks a signature of key over input inputIndex of tx, as made by
// SignTapscript.
func VerifyTapscriptSignature(
	key XOnlyPubKey, sig []byte, tx *wire.MsgTx, prevouts []*wire.TxOut, inputIndex int, script *MultiATaprootScript,
) error {
	hasher, err := NewSigHasher(tx, prevouts)
	if err != nil {
		return err
	}

	return hasher.Verify(key, sig, inputIndex, script)
}

// PoPHash returns the BIP340 tagged hash of msg under PoPTag, the digest a proof of
// possession signs. msg is the caller's message, for the registration it is the keccak256
// hash of the validator address with its prefix.
func PoPHash(msg []byte) [32]byte {
	return *chainhash.TaggedHash([]byte(PoPTag), msg)
}

// SignPoP signs a proof of possession for msg: a BIP340 signature over PoPHash(msg). It
// returns the 64-byte signature.
func (k *Key) SignPoP(msg []byte) ([]byte, error) {
	return k.signHashRandom(PoPHash(msg))
}

// VerifyPoP checks a proof of possession made by SignPoP.
func VerifyPoP(key XOnlyPubKey, msg, sig []byte) error {
	return verifyHash(key, PoPHash(msg), sig)
}
