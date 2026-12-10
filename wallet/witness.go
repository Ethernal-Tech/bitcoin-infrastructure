package wallet

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/wire/v2"
)

// ErrInvalidWitness is wrapped by every error of a malformed or non-verifying BitcoinKeyWitness.
var ErrInvalidWitness = errors.New("invalid witness")

// ErrKeyNotInScript is wrapped by the error of signing or verifying with a key that is not in
// the script of the group it is asked to sign.
var ErrKeyNotInScript = errors.New("key is not in the script")

const inputSignatureSize = 2 + SignatureSize

// InputSignature is the signature of one input of a batch: the input's index in the combined
// index space of Batch (b's inputs, then cancel_b's) and a 64-byte BIP340 signature.
type InputSignature struct {
	InputIndex uint16
	Signature  [SignatureSize]byte
}

// BitcoinKeyWitness is what one validator key contributes to a batch: its signatures over the
// inputs its script controls. Layout:
//
//	xOnlyPubKey (32 B) ‖ count (CompactSize) ‖ count × [ inputIndex (u16 LE) ‖ schnorrSig (64 B) ]
//
// A validator sends two: the payment witness (the key of the bridging script, one entry per
// bridging input of b) and the fee witness (the key of the fee script, one entry per fee input
// of b, then one per input of cancel_b).
type BitcoinKeyWitness struct {
	PubKey     XOnlyPubKey
	Signatures []InputSignature
}

// Encode serializes the witness. It fails when there are more than MaxWitnessSignatures entries,
// which no decoder would accept.
func (w *BitcoinKeyWitness) Encode() ([]byte, error) {
	if w == nil {
		return nil, fmt.Errorf("%w: nil witness", ErrInvalidWitness)
	}

	if len(w.Signatures) > MaxWitnessSignatures {
		return nil, fmt.Errorf("%w: %d signatures, the maximum is %d",
			ErrInvalidWitness, len(w.Signatures), MaxWitnessSignatures)
	}

	if _, err := w.PubKey.parse(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidWitness, err)
	}

	var buf bytes.Buffer

	buf.Write(w.PubKey[:])

	if err := wire.WriteVarInt(&buf, 0, uint64(len(w.Signatures))); err != nil {
		return nil, fmt.Errorf("write count: %w", err)
	}

	for _, s := range w.Signatures {
		buf.Write(binary.LittleEndian.AppendUint16(nil, s.InputIndex))
		buf.Write(s.Signature[:])
	}

	return buf.Bytes(), nil
}

// DecodeBitcoinKeyWitness parses a witness strictly: the key must be a valid x-only key, the
// count a canonical CompactSize of at most MaxWitnessSignatures, the entries exactly 66 bytes
// each, and nothing may follow them. It never panics. It does not check the signatures or the
// order of the entries (see BitcoinKeyWitness.Verify).
func DecodeBitcoinKeyWitness(data []byte) (*BitcoinKeyWitness, error) {
	r := &recordReader{data: data}

	rawKey, err := r.take(XOnlyPubKeySize)
	if err != nil {
		return nil, fmt.Errorf("%w: public key: %w", ErrInvalidWitness, err)
	}

	key, err := ParseXOnlyPubKey(rawKey)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidWitness, err)
	}

	count, err := r.compactSize()
	if err != nil {
		return nil, fmt.Errorf("%w: count: %w", ErrInvalidWitness, err)
	}

	if count > MaxWitnessSignatures {
		return nil, fmt.Errorf("%w: %d signatures, the maximum is %d", ErrInvalidWitness, count, MaxWitnessSignatures)
	}

	if uint64(r.remaining()) != count*inputSignatureSize { //nolint:gosec // remaining is non-negative
		return nil, fmt.Errorf("%w: %d bytes after the count, want %d for %d signatures",
			ErrInvalidWitness, r.remaining(), count*inputSignatureSize, count)
	}

	w := &BitcoinKeyWitness{PubKey: key, Signatures: make([]InputSignature, count)}

	for i := range w.Signatures {
		entry, err := r.take(inputSignatureSize)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidWitness, err)
		}

		w.Signatures[i].InputIndex = binary.LittleEndian.Uint16(entry)
		copy(w.Signatures[i].Signature[:], entry[2:])
	}

	return w, nil
}

// Verify checks the witness against the batch with the rules of the Blade precompile:
//
//  1. the witness key is registered, the key the caller expects for this witness;
//  2. the key is in the bridging script (the witness is a payment witness) or in the fee script
//     (a fee witness), and in neither is an error;
//  3. there is one entry per input of its group (for the fee group: the fee inputs of b, then
//     every input of cancel_b), at most MaxWitnessSignatures;
//  4. the entries are strictly ascending by index and cover exactly that index set;
//  5. every signature is a valid BIP340 signature, over the BIP341 script-path sighash of that
//     input computed here from the batch.
func (w *BitcoinKeyWitness) Verify(batch *Batch, registered XOnlyPubKey) error {
	hashers, err := newBatchHashers(batch)
	if err != nil {
		return err
	}

	return hashers.verify(w, registered)
}

func (h *batchHashers) verify(w *BitcoinKeyWitness, registered XOnlyPubKey) error {
	if w == nil {
		return fmt.Errorf("%w: nil witness", ErrInvalidWitness)
	}

	if w.PubKey != registered {
		return fmt.Errorf("%w: witness key is not the registered key", ErrInvalidWitness)
	}

	var group InputGroup

	switch {
	case h.batch.Bridge.KeyIndex(w.PubKey) >= 0:
		group = GroupBridging
	case h.batch.Fee.KeyIndex(w.PubKey) >= 0:
		group = GroupFee
	default:
		return fmt.Errorf("%w: %w: %s is in neither the bridging nor the fee script",
			ErrInvalidWitness, ErrKeyNotInScript, w.PubKey)
	}

	want := h.groupIndexes(group)

	if len(w.Signatures) > MaxWitnessSignatures || len(w.Signatures) != len(want) {
		return fmt.Errorf("%w: %d signatures, the %s group has %d inputs",
			ErrInvalidWitness, len(w.Signatures), groupName(group), len(want))
	}

	for i, s := range w.Signatures {
		if int(s.InputIndex) != want[i] {
			return fmt.Errorf("%w: signature %d has input index %d, want %d (ascending, one per input)",
				ErrInvalidWitness, i, s.InputIndex, want[i])
		}

		hasher, local, script := h.target(want[i])

		if err := hasher.Verify(w.PubKey, s.Signature[:], local, script); err != nil {
			return fmt.Errorf("%w: signature %d (input %d): %w", ErrInvalidWitness, i, s.InputIndex, err)
		}
	}

	return nil
}

// BatchVerifier verifies many witnesses against one batch record. It decodes the record and
// prepares the sighash computation once; use it instead of VerifyBatchWitness when checking
// the witnesses of all validators. It is safe for concurrent use.
type BatchVerifier struct {
	hashers *batchHashers
}

// NewBatchVerifier decodes and validates the record.
func NewBatchVerifier(record []byte) (*BatchVerifier, error) {
	batch, err := DecodeBatch(record)
	if err != nil {
		return nil, err
	}

	hashers, err := newBatchHashers(batch)
	if err != nil {
		return nil, err
	}

	return &BatchVerifier{hashers: hashers}, nil
}

// Batch returns a deep copy of the decoded batch; changing it does not affect the verifier.
func (v *BatchVerifier) Batch() *Batch {
	return v.hashers.batch.clone()
}

// Verify decodes the witness bytes and checks them as BitcoinKeyWitness.Verify does.
func (v *BatchVerifier) Verify(witness []byte, registered XOnlyPubKey) error {
	w, err := DecodeBitcoinKeyWitness(witness)
	if err != nil {
		return err
	}

	return v.hashers.verify(w, registered)
}

// VerifyBatchWitness is the check of the Blade precompile on raw bytes: it decodes the batch
// record and the witness and verifies the witness against the registered key. For several
// witnesses of one record, use NewBatchVerifier.
func VerifyBatchWitness(record, witness []byte, registered XOnlyPubKey) error {
	v, err := NewBatchVerifier(record)
	if err != nil {
		return err
	}

	return v.Verify(witness, registered)
}

func groupName(g InputGroup) string {
	if g == GroupFee {
		return "fee"
	}

	return "bridging"
}
