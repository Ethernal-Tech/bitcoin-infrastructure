package wallet

import "fmt"

// CreateTxWitness signs a batch for one validator. It computes every BIP341 sighash itself from
// the batch (SIGHASH_DEFAULT, script path, the leaf hash of the group's script) and signs each
// input the wallet's keys control, with fresh random aux_rand per signature.
//
// It returns the payment witness, signed with the multisig key over the bridging inputs of b,
// and the fee witness, signed with the fee key over the fee inputs of b and every input of
// cancel_b. The two keys must be in the bridging and the fee script of the batch (otherwise the
// error wraps ErrKeyNotInScript).
//
// The signature commits to everything in the batch, outputs included. Sign only a batch the
// caller built itself from its own view of the chain, or a record whose bytes equal, byte for
// byte, the record the caller built (EncodeBatch of its own batch). Signing a record received
// from another party without that comparison signs whatever the sender chose to pay out.
func CreateTxWitness(batch *Batch, signer *Wallet) (payment, fee *BitcoinKeyWitness, err error) {
	if err := signer.validate(); err != nil {
		return nil, nil, err
	}

	hashers, err := newBatchHashers(batch)
	if err != nil {
		return nil, nil, err
	}

	if payment, err = hashers.sign(signer.MultiSig, GroupBridging); err != nil {
		return nil, nil, fmt.Errorf("payment witness: %w", err)
	}

	if fee, err = hashers.sign(signer.Fee, GroupFee); err != nil {
		return nil, nil, fmt.Errorf("fee witness: %w", err)
	}

	return payment, fee, nil
}

func (h *batchHashers) sign(key *Key, group InputGroup) (*BitcoinKeyWitness, error) {
	if h.batch.scriptOf(group).KeyIndex(key.PublicKey()) < 0 {
		return nil, fmt.Errorf("%w: the %s script of the batch", ErrKeyNotInScript, groupName(group))
	}

	indexes := h.groupIndexes(group)
	w := &BitcoinKeyWitness{PubKey: key.PublicKey(), Signatures: make([]InputSignature, 0, len(indexes))}

	for _, index := range indexes {
		hasher, local, script := h.target(index)

		sig, err := hasher.Sign(key, local, script)
		if err != nil {
			return nil, fmt.Errorf("sign input %d: %w", index, err)
		}

		entry := InputSignature{InputIndex: uint16(index)} //nolint:gosec // index < 65536: a batch has at most 10,000 B
		copy(entry.Signature[:], sig)

		w.Signatures = append(w.Signatures, entry)
	}

	return w, nil
}
