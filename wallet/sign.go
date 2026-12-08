package wallet

import (
	"errors"
	"fmt"
	"slices"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// PoPTag is the BIP340 tag that separates proof-of-possession hashes from transaction
// sighashes, so a PoP signature is never valid for a spend and the other way round.
const PoPTag = "Skyline/BTC/PoP"

// SignTapscript signs input inputIndex of tx, which spends an output of script through its
// single leaf, with SIGHASH_DEFAULT. The sighash is computed here from tx and the spent
// outputs of all inputs (prevouts, in input order). The key must be one of the script's keys
// and the spent output must be the script's own output; both are checked, so a wallet cannot
// be asked to sign for a script it does not belong to. It returns the 64-byte signature.
func (k *Key) SignTapscript(
	tx *wire.MsgTx, prevouts []*wire.TxOut, inputIndex int, script *MultiATaprootScript,
) ([]byte, error) {
	digest, err := script.checkedSigHash(tx, prevouts, inputIndex)
	if err != nil {
		return nil, err
	}

	if script.KeyIndex(k.pub) < 0 {
		return nil, fmt.Errorf("key %s is not part of the script", k.pub)
	}

	return k.signHashRandom(digest)
}

// VerifyTapscriptSignature checks a signature of key over input inputIndex of tx, as made by
// SignTapscript.
func VerifyTapscriptSignature(
	key XOnlyPubKey, sig []byte, tx *wire.MsgTx, prevouts []*wire.TxOut, inputIndex int, script *MultiATaprootScript,
) error {
	digest, err := script.checkedSigHash(tx, prevouts, inputIndex)
	if err != nil {
		return err
	}

	return verifyHash(key, digest, sig)
}

func (s *MultiATaprootScript) checkedSigHash(
	tx *wire.MsgTx, prevouts []*wire.TxOut, inputIndex int,
) ([32]byte, error) {
	if inputIndex >= 0 && inputIndex < len(prevouts) && prevouts[inputIndex] != nil &&
		!slices.Equal(prevouts[inputIndex].PkScript, s.PkScript()) {
		return [32]byte{}, errors.New("input does not spend an output of the script")
	}

	return TapscriptSigHash(tx, prevouts, inputIndex, s.leaf)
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
