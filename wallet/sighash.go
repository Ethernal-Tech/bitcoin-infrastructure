package wallet

import (
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// TapscriptSigHash computes the BIP341 signature hash of a script-path spend with
// SIGHASH_DEFAULT: ext_flag 1, the hash of the given leaf script (leaf version 0xc0),
// key_version 0 and codesep_pos 0xffffffff, without annex. prevouts holds the output spent by every input of tx,
// in input order (amount and scriptPubKey), as BIP341 commits to all of them.
func TapscriptSigHash(tx *wire.MsgTx, prevouts []*wire.TxOut, inputIndex int, leafScript []byte) ([32]byte, error) {
	leaf := txscript.NewBaseTapLeaf(leafScript)

	return sigHash(tx, prevouts, inputIndex, txscript.SigHashDefault, &leaf)
}

// sigHash computes a BIP341 signature hash. A nil leaf selects a key-path spend. Only
// the tests use other hash types or the key path.
func sigHash(
	tx *wire.MsgTx, prevouts []*wire.TxOut, inputIndex int, hashType txscript.SigHashType, leaf *txscript.TapLeaf,
) ([32]byte, error) {
	var out [32]byte

	if tx == nil {
		return out, errors.New("nil transaction")
	}

	if inputIndex < 0 || inputIndex >= len(tx.TxIn) {
		return out, fmt.Errorf("input index %d out of range for %d inputs", inputIndex, len(tx.TxIn))
	}

	if len(prevouts) != len(tx.TxIn) {
		return out, fmt.Errorf("need %d prevouts (one per input), got %d", len(tx.TxIn), len(prevouts))
	}

	fetched := make(map[wire.OutPoint]*wire.TxOut, len(prevouts))

	for i, in := range tx.TxIn {
		if prevouts[i] == nil {
			return out, fmt.Errorf("prevout of input %d is nil", i)
		}

		if _, dup := fetched[in.PreviousOutPoint]; dup {
			return out, fmt.Errorf("input %d spends outpoint %s twice", i, in.PreviousOutPoint)
		}

		fetched[in.PreviousOutPoint] = prevouts[i]
	}

	fetcher := txscript.NewMultiPrevOutFetcher(fetched)
	hashes := txscript.NewTxSigHashes(tx, fetcher)

	var (
		digest []byte
		err    error
	)

	if leaf == nil {
		digest, err = txscript.CalcTaprootSignatureHash(hashes, hashType, tx, inputIndex, fetcher)
	} else {
		digest, err = txscript.CalcTapscriptSignaturehash(hashes, hashType, tx, inputIndex, fetcher, *leaf)
	}

	if err != nil {
		return out, fmt.Errorf("compute sighash: %w", err)
	}

	if len(digest) != len(out) {
		return out, fmt.Errorf("sighash has %d bytes", len(digest))
	}

	copy(out[:], digest)

	return out, nil
}
