package wallet

import (
	"errors"
	"fmt"
	"slices"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// SigHasher computes, signs and verifies the BIP341 script-path signature hashes of the inputs
// of one transaction. NewSigHasher validates the transaction and the spent outputs once and
// caches the precomputed hashes, so signing many inputs does not repeat that work.
//
// Every digest is SIGHASH_DEFAULT with ext_flag 1, the hash of the script's leaf (leaf version
// 0xc0), key_version 0, codesep_pos 0xffffffff and no annex. A SigHasher works on a private
// copy of the transaction and the spent outputs, so later changes to the caller's values do
// not affect it; TxHash tells what is being signed.
type SigHasher struct {
	tx       *wire.MsgTx
	prevouts []*wire.TxOut
	fetcher  txscript.PrevOutputFetcher
	hashes   *txscript.TxSigHashes
}

// NewSigHasher creates a SigHasher for tx. prevouts holds the output spent by every input of
// tx, in input order (amount and scriptPubKey), because BIP341 commits to all of them. Both
// are copied.
func NewSigHasher(tx *wire.MsgTx, prevouts []*wire.TxOut) (*SigHasher, error) {
	if tx == nil {
		return nil, errors.New("nil transaction")
	}

	if len(prevouts) != len(tx.TxIn) {
		return nil, fmt.Errorf("need %d prevouts (one per input), got %d", len(tx.TxIn), len(prevouts))
	}

	tx = tx.Copy()
	fetched := make(map[wire.OutPoint]*wire.TxOut, len(prevouts))
	owned := make([]*wire.TxOut, len(prevouts))

	for i, p := range prevouts {
		if p == nil {
			return nil, fmt.Errorf("prevout of input %d is nil", i)
		}

		owned[i] = wire.NewTxOut(p.Value, slices.Clone(p.PkScript))
		outpoint := tx.TxIn[i].PreviousOutPoint

		if _, dup := fetched[outpoint]; dup {
			return nil, fmt.Errorf("input %d spends outpoint %s twice", i, outpoint)
		}

		fetched[outpoint] = owned[i]
	}

	fetcher := txscript.NewMultiPrevOutFetcher(fetched)

	return &SigHasher{
		tx:       tx,
		prevouts: owned,
		fetcher:  fetcher,
		hashes:   txscript.NewTxSigHashes(tx, fetcher),
	}, nil
}

// TxHash returns the txid of the transaction the hasher signs, so callers can check that it
// is the transaction they mean to sign. The witness data is not part of it.
func (h *SigHasher) TxHash() chainhash.Hash {
	return h.tx.TxHash()
}

// SigHash returns the digest of input inputIndex, which must spend an output of script. It
// fails when the spent output's scriptPubKey is not the script's.
func (h *SigHasher) SigHash(inputIndex int, script *MultiATaprootScript) ([32]byte, error) {
	if script == nil {
		return [32]byte{}, errors.New("nil script")
	}

	if inputIndex >= 0 && inputIndex < len(h.prevouts) &&
		!slices.Equal(h.prevouts[inputIndex].PkScript, script.pkScript) {
		return [32]byte{}, errors.New("input does not spend an output of the script")
	}

	return h.leafSigHash(inputIndex, script.leaf)
}

// leafSigHash computes the digest for any leaf script without checking the spent output.
func (h *SigHasher) leafSigHash(inputIndex int, leafScript []byte) ([32]byte, error) {
	var out [32]byte

	if inputIndex < 0 || inputIndex >= len(h.tx.TxIn) {
		return out, fmt.Errorf("input index %d out of range for %d inputs", inputIndex, len(h.tx.TxIn))
	}

	digest, err := txscript.CalcTapscriptSignaturehash(
		h.hashes, txscript.SigHashDefault, h.tx, inputIndex, h.fetcher, txscript.NewBaseTapLeaf(leafScript))
	if err != nil {
		return out, fmt.Errorf("compute sighash: %w", err)
	}

	if len(digest) != len(out) {
		return out, fmt.Errorf("sighash has %d bytes", len(digest))
	}

	copy(out[:], digest)

	return out, nil
}

// Sign signs input inputIndex with key and returns the 64-byte signature. It computes the
// digest itself. The key must be one of the script's keys and the spent output must be the
// script's own output, so a wallet cannot be asked to sign for a script it does not belong to.
func (h *SigHasher) Sign(key *Key, inputIndex int, script *MultiATaprootScript) ([]byte, error) {
	if !key.valid() {
		return nil, errNoKey
	}

	digest, err := h.SigHash(inputIndex, script)
	if err != nil {
		return nil, err
	}

	if script.KeyIndex(key.pub) < 0 {
		return nil, fmt.Errorf("key %s is not part of the script", key.pub)
	}

	return key.signHashRandom(digest)
}

// Verify checks a signature of key over input inputIndex, as made by Sign.
func (h *SigHasher) Verify(key XOnlyPubKey, sig []byte, inputIndex int, script *MultiATaprootScript) error {
	digest, err := h.SigHash(inputIndex, script)
	if err != nil {
		return err
	}

	return verifyHash(key, digest, sig)
}
