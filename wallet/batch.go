package wallet

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

const (
	// BatchRecordVersion is the first byte of the record of a batch without runes.
	BatchRecordVersion = 0x01
	// BatchRecordVersionRunes is the first byte of the record of a batch with runes at its inputs.
	BatchRecordVersionRunes = 0x02
	// BatchTxVersion is the transaction version (TRUC) of the batch and of its cancel.
	BatchTxVersion = 3
	// MaxBatchTxSize bounds the unsigned serialization of each transaction of a batch. A TRUC
	// transaction has at most 10,000 vB, and the stripped bytes weigh 4 WU each.
	MaxBatchTxSize = 10_000
	// MaxWitnessSignatures caps the signatures of one BitcoinKeyWitness. The largest TRUC batch
	// at the smallest supported quorum has 73 inputs.
	MaxWitnessSignatures = 80

	// maxSatoshi is the largest amount of satoshis that can exist.
	maxSatoshi = 21_000_000 * 100_000_000
	// maxLeafSize is the size of the largest multi_a leaf: MaxMultiSigKeys keys, OP_k and
	// OP_NUMEQUAL.
	maxLeafSize = (XOnlyPubKeySize+2)*MaxMultiSigKeys + 2
	// p2trScriptSize is the size of a P2TR scriptPubKey: OP_1, a 32-byte push, the output key.
	p2trScriptSize = 2 + XOnlyPubKeySize
	// maxLeafK is the largest k a record leaf may use, because k is a single OP_1..OP_16.
	maxLeafK = 16

	minTxInputSize  = 32 + 4 + 1 + 4 // outpoint, empty scriptSig length, sequence
	minTxOutputSize = 8 + 1          // value, scriptPubKey length
)

// ErrInvalidBatch is wrapped by every error of a malformed or inconsistent batch.
var ErrInvalidBatch = errors.New("invalid batch")

// InputGroup says which script an input of a batch spends.
type InputGroup uint8

const (
	// GroupBridging inputs spend the bridging address and are signed by the payment keys.
	GroupBridging InputGroup = 0
	// GroupFee inputs spend the fee address and are signed by the fee keys.
	GroupFee InputGroup = 1
)

// Batch is a Bitcoin payout the validators sign: the unsigned batch transaction b, the amount
// and group of every input, the two scripts, and optionally cancel_b.
//
// cancel_b spends exactly the fee-group inputs of b, in b's order, so its amounts and script are
// b's and are not repeated. A witness indexes the inputs of b first (0 .. len(b.TxIn)-1) and then
// those of cancel_b (len(b.TxIn)+j for its input j).
//
// All fields are validated by Validate; EncodeBatch, CreateTxWitness and the assembly functions
// call it, so a Batch built by hand is as strictly checked as a decoded one.
type Batch struct {
	// Tx is the unsigned batch transaction b: version 3, no scriptSigs, no witnesses.
	Tx *wire.MsgTx
	// Amounts holds the value in satoshis of the output spent by each input of Tx.
	Amounts []int64
	// Groups holds the script group of each input of Tx.
	Groups []InputGroup
	// Bridge and Fee are the scripts of the two groups. They share no key.
	Bridge *MultiATaprootScript
	Fee    *MultiATaprootScript
	// Cancel is the unsigned cancel_b, or nil when the batch has none.
	Cancel *wire.MsgTx
	// Runes are the runes at the inputs of Tx, nil when there are none.
	Runes *BatchRunes
}

// TxHash returns the txid of b, which is the identity of the batch.
// A nil Batch, or one without Tx, has no identity: TxHash returns the zero hash for it rather
// than panicking. Use TxHash only on a batch that passed Validate or came from DecodeBatch;
// BatchTxHash(record) is the safe way to get the hash of a record.
func (b *Batch) TxHash() chainhash.Hash {
	if b == nil || b.Tx == nil {
		return chainhash.Hash{}
	}

	return b.Tx.TxHash()
}

// BatchTxHash decodes a batch record and returns the txid of its batch transaction.
func BatchTxHash(record []byte) (chainhash.Hash, error) {
	batch, err := DecodeBatch(record)
	if err != nil {
		return chainhash.Hash{}, err
	}

	return batch.TxHash(), nil
}

// Validate checks every rule of the record format: both transactions are version 3, unsigned,
// have inputs and outputs and at most MaxBatchTxSize bytes; there is one amount (1 to 21e14
// sats) and one known group per input of b; no outpoint is spent twice; both scripts are
// well-formed (k at most OP_16) and share no key; cancel_b, when present, spends exactly b's
// fee-group outpoints in b's order; and the runes at the inputs, when there are any, go where the
// runestone of b says and nowhere else (see BatchRunes).
func (b *Batch) Validate() error {
	if b == nil || b.Tx == nil {
		return fmt.Errorf("%w: no batch transaction", ErrInvalidBatch)
	}

	if err := validateBatchTx(b.Tx, "b"); err != nil {
		return err
	}

	inputs := len(b.Tx.TxIn)
	if len(b.Amounts) != inputs || len(b.Groups) != inputs {
		return fmt.Errorf("%w: b has %d inputs, %d amounts and %d groups",
			ErrInvalidBatch, inputs, len(b.Amounts), len(b.Groups))
	}

	for i, amount := range b.Amounts {
		if amount < 1 || amount > maxSatoshi {
			return fmt.Errorf("%w: amount %d of input %d is out of range", ErrInvalidBatch, amount, i)
		}

		if b.Groups[i] != GroupBridging && b.Groups[i] != GroupFee {
			return fmt.Errorf("%w: input %d has unknown group tag %d", ErrInvalidBatch, i, b.Groups[i])
		}
	}

	if err := validateBatchScripts(b.Bridge, b.Fee); err != nil {
		return err
	}

	if err := checkFunds(b.Tx, b.Amounts, "b"); err != nil {
		return err
	}

	seen := make(map[wire.OutPoint]struct{}, inputs)

	for i, in := range b.Tx.TxIn {
		if _, dup := seen[in.PreviousOutPoint]; dup {
			return fmt.Errorf("%w: b spends outpoint %s twice (input %d)", ErrInvalidBatch, in.PreviousOutPoint, i)
		}

		seen[in.PreviousOutPoint] = struct{}{}
	}

	if b.Cancel != nil {
		if err := b.validateCancel(); err != nil {
			return err
		}
	}

	if err := b.validateSignable(); err != nil {
		return err
	}

	return b.validateRunes()
}

// maxBatchVSize is the TRUC limit on the virtual size of a transaction, witnesses included.
const maxBatchVSize = 10_000

// witnessSize is the serialized witness of one input as the assembly builds it: the item count,
// k signatures (65 bytes with their length), n-k empty items (1 byte), the leaf and the control
// block, each with its length.
func (s *MultiATaprootScript) witnessSize() int {
	size := wire.VarIntSerializeSize(uint64(s.N() + 2)) //nolint:gosec // N is 1..20
	size += s.K()*(1+SignatureSize) + (s.N() - s.K())
	size += wire.VarIntSerializeSize(uint64(len(s.leaf))) + len(s.leaf)
	size += wire.VarIntSerializeSize(uint64(len(s.controlBlk))) + len(s.controlBlk)

	return size
}

// WitnessSize returns the serialized size in bytes of the witness the assembly builds for an
// input spending this script: the exact figure SignedVSize uses, so a builder that sizes inputs
// with it can never disagree with the batch's own size check.
func (s *MultiATaprootScript) WitnessSize() int {
	return s.witnessSize()
}

// assembledVSize is the exact virtual size of tx after the assembly has filled in the witness
// of every input with the script scriptOf(i) returns: weight = 4 x stripped size + witness bytes
// + 2 (segwit marker and flag), vsize = weight / 4 rounded up.
func assembledVSize(tx *wire.MsgTx, scriptOf func(i int) *MultiATaprootScript) int {
	weight := 4*tx.SerializeSizeStripped() + 2

	for i := range tx.TxIn {
		weight += scriptOf(i).witnessSize()
	}

	return (weight + 3) / 4
}

// SignedVSize returns the exact virtual size of b and of cancel_b (0 without one) once the
// assembly has signed them. It validates the batch first.
func (b *Batch) SignedVSize() (vsize, cancelVSize int, err error) {
	if err := b.Validate(); err != nil {
		return 0, 0, err
	}

	vsize = assembledVSize(b.Tx, func(i int) *MultiATaprootScript { return b.scriptOf(b.Groups[i]) })

	if b.Cancel != nil {
		cancelVSize = assembledVSize(b.Cancel, func(int) *MultiATaprootScript { return b.Fee })
	}

	return vsize, cancelVSize, nil
}

// validateSignable requires that a key can sign its whole group in one witness (the entries of
// a witness are capped at MaxWitnessSignatures; the fee group counts b's fee inputs and every
// input of cancel_b) and that b and cancel_b fit the TRUC size limit once signed.
func (b *Batch) validateSignable() error {
	bridging, fee := 0, 0

	for _, g := range b.Groups {
		if g == GroupFee {
			fee++
		} else {
			bridging++
		}
	}

	if b.Cancel != nil {
		fee += len(b.Cancel.TxIn)
	}

	if bridging > MaxWitnessSignatures || fee > MaxWitnessSignatures {
		return fmt.Errorf("%w: a witness would need %d bridging or %d fee signatures, the maximum is %d",
			ErrInvalidBatch, bridging, fee, MaxWitnessSignatures)
	}

	size := assembledVSize(b.Tx, func(i int) *MultiATaprootScript { return b.scriptOf(b.Groups[i]) })
	if size > maxBatchVSize {
		return fmt.Errorf("%w: b would have %d vB once signed, the TRUC maximum is %d",
			ErrInvalidBatch, size, maxBatchVSize)
	}

	if b.Cancel != nil {
		size = assembledVSize(b.Cancel, func(int) *MultiATaprootScript { return b.Fee })
		if size > maxBatchVSize {
			return fmt.Errorf("%w: cancel_b would have %d vB once signed, the TRUC maximum is %d",
				ErrInvalidBatch, size, maxBatchVSize)
		}
	}

	return nil
}

func (b *Batch) validateCancel() error {
	if err := validateBatchTx(b.Cancel, "cancel_b"); err != nil {
		return err
	}

	feeInputs := b.feeInputIndexes()
	if len(feeInputs) == 0 {
		return fmt.Errorf("%w: cancel_b requires at least one fee input in b", ErrInvalidBatch)
	}

	feeAmounts := make([]int64, len(feeInputs))
	for j, i := range feeInputs {
		feeAmounts[j] = b.Amounts[i]
	}

	if err := checkFunds(b.Cancel, feeAmounts, "cancel_b"); err != nil {
		return err
	}

	if len(b.Cancel.TxIn) != len(feeInputs) {
		return fmt.Errorf("%w: cancel_b has %d inputs, b has %d fee inputs",
			ErrInvalidBatch, len(b.Cancel.TxIn), len(feeInputs))
	}

	for j, in := range b.Cancel.TxIn {
		if in.PreviousOutPoint != b.Tx.TxIn[feeInputs[j]].PreviousOutPoint {
			return fmt.Errorf("%w: cancel_b input %d is not b's fee input %d", ErrInvalidBatch, j, j)
		}
	}

	return nil
}

// clone returns a deep copy: transactions, slices and scripts share nothing with b.
func (b *Batch) clone() *Batch {
	c := &Batch{
		Tx:      b.Tx.Copy(),
		Amounts: slices.Clone(b.Amounts),
		Groups:  slices.Clone(b.Groups),
		Bridge:  b.Bridge.clone(),
		Fee:     b.Fee.clone(),
		Runes:   b.Runes.clone(),
	}

	if b.Cancel != nil {
		c.Cancel = b.Cancel.Copy()
	}

	return c
}

// feeInputIndexes returns the input indexes of b that are in the fee group, ascending.
func (b *Batch) feeInputIndexes() []int {
	var out []int

	for i, g := range b.Groups {
		if g == GroupFee {
			out = append(out, i)
		}
	}

	return out
}

// checkFunds requires that the outputs of tx do not pay more than the spent amounts, and that
// neither total exceeds the supply. Every amount and output is already within 0..maxSatoshi, so
// stopping at the first total above maxSatoshi keeps the sums from overflowing.
func checkFunds(tx *wire.MsgTx, amounts []int64, name string) error {
	var in, out int64

	for _, a := range amounts {
		if in += a; in > maxSatoshi {
			return fmt.Errorf("%w: the inputs of %s exceed the supply", ErrInvalidBatch, name)
		}
	}

	for _, o := range tx.TxOut {
		if out += o.Value; out > maxSatoshi {
			return fmt.Errorf("%w: the outputs of %s exceed the supply", ErrInvalidBatch, name)
		}
	}

	if out > in {
		return fmt.Errorf("%w: %s pays %d sats but spends only %d", ErrInvalidBatch, name, out, in)
	}

	return nil
}

func validateBatchTx(tx *wire.MsgTx, name string) error {
	if tx.Version != BatchTxVersion {
		return fmt.Errorf("%w: %s has version %d, want %d", ErrInvalidBatch, name, tx.Version, BatchTxVersion)
	}

	if len(tx.TxIn) == 0 || len(tx.TxOut) == 0 {
		return fmt.Errorf("%w: %s has %d inputs and %d outputs", ErrInvalidBatch, name, len(tx.TxIn), len(tx.TxOut))
	}

	for i, in := range tx.TxIn {
		if in == nil {
			return fmt.Errorf("%w: input %d of %s is nil", ErrInvalidBatch, i, name)
		}

		if in.PreviousOutPoint.Hash == (chainhash.Hash{}) && in.PreviousOutPoint.Index == math.MaxUint32 {
			return fmt.Errorf("%w: input %d of %s has a null previous outpoint", ErrInvalidBatch, i, name)
		}

		if len(in.SignatureScript) != 0 || len(in.Witness) != 0 {
			return fmt.Errorf("%w: input %d of %s is not unsigned", ErrInvalidBatch, i, name)
		}
	}

	for i, out := range tx.TxOut {
		if out == nil {
			return fmt.Errorf("%w: output %d of %s is nil", ErrInvalidBatch, i, name)
		}

		if out.Value < 0 || out.Value > maxSatoshi {
			return fmt.Errorf("%w: output %d of %s has value %d out of range", ErrInvalidBatch, i, name, out.Value)
		}
	}

	if size := tx.SerializeSizeStripped(); size > MaxBatchTxSize {
		return fmt.Errorf("%w: %s has %d bytes, the maximum is %d", ErrInvalidBatch, name, size, MaxBatchTxSize)
	}

	return nil
}

func validateBatchScripts(bridge, fee *MultiATaprootScript) error {
	for _, c := range []struct {
		name   string
		script *MultiATaprootScript
	}{{"bridging", bridge}, {"fee", fee}} {
		if c.script == nil || c.script.N() == 0 || c.script.K() > maxLeafK {
			return fmt.Errorf("%w: missing or unsupported %s script", ErrInvalidBatch, c.name)
		}
	}

	for _, key := range bridge.keys {
		if fee.KeyIndex(key) >= 0 {
			return fmt.Errorf("%w: key %s is in both the bridging and the fee script", ErrInvalidBatch, key)
		}
	}

	return nil
}

// EncodeBatch serializes the batch record:
//
//	version (0x01, or 0x02 with runes)
//	‖ b                    unsigned, no-witness serialization
//	‖ amounts              8-byte little-endian per input of b
//	‖ groups               1 byte per input of b: 0 bridging, 1 fee
//	[‖ runes]              only and always with version 0x02:
//	                       rune id: block (8 bytes) ‖ transaction (4 bytes), little-endian
//	                       ‖ number of inputs with runes (CompactSize, at least 1)
//	                       ‖ per input, ascending: index (CompactSize) ‖ amount (16-byte little-endian)
//	‖ bridging scriptPubKey ‖ bridging leaf    each CompactSize length ‖ bytes
//	‖ fee scriptPubKey ‖ fee leaf
//	[‖ cancel_b]           unsigned, no-witness serialization; last, nothing follows it
//
// The batch is validated first, so the output always decodes to an equal batch.
func EncodeBatch(batch *Batch) ([]byte, error) {
	if err := batch.Validate(); err != nil {
		return nil, err
	}

	var buf bytes.Buffer

	version := byte(BatchRecordVersion)
	if batch.Runes != nil {
		version = BatchRecordVersionRunes
	}

	buf.WriteByte(version)

	if err := batch.Tx.SerializeNoWitness(&buf); err != nil {
		return nil, fmt.Errorf("serialize b: %w", err)
	}

	var amount [8]byte

	for _, a := range batch.Amounts {
		binary.LittleEndian.PutUint64(amount[:], uint64(a)) //nolint:gosec // Validate bounds it to 1..maxSatoshi
		buf.Write(amount[:])
	}

	for _, g := range batch.Groups {
		buf.WriteByte(byte(g))
	}

	if batch.Runes != nil {
		if err := batch.Runes.write(&buf); err != nil {
			return nil, err
		}
	}

	for _, field := range [][]byte{batch.Bridge.pkScript, batch.Bridge.leaf, batch.Fee.pkScript, batch.Fee.leaf} {
		if err := wire.WriteVarInt(&buf, 0, uint64(len(field))); err != nil {
			return nil, fmt.Errorf("write length: %w", err)
		}

		buf.Write(field)
	}

	if batch.Cancel != nil {
		if err := batch.Cancel.SerializeNoWitness(&buf); err != nil {
			return nil, fmt.Errorf("serialize cancel_b: %w", err)
		}
	}

	return buf.Bytes(), nil
}

// DecodeBatch parses and validates a batch record with every rule of the format: the exact
// version byte, canonical CompactSize values, sizes bounded before anything is allocated, both
// scriptPubKeys equal to the P2TR output of their leaf, and no byte after the record. It
// returns an error wrapping ErrInvalidBatch for any malformed input and never panics.
//
// DecodeBatch ends with Validate, so decoder and encoder accept the same batches. Validate has
// two rules beyond the byte-level format, both deliberate: no outpoint is spent twice (Bitcoin
// rejects such a transaction anyway, and the sighash prevouts would be ambiguous), and no group
// needs more than MaxWitnessSignatures entries in one witness (it could not be signed).
func DecodeBatch(data []byte) (*Batch, error) {
	r := &recordReader{data: data}

	version, err := r.byte()
	if err != nil || (version != BatchRecordVersion && version != BatchRecordVersionRunes) {
		return nil, fmt.Errorf("%w: unsupported record version", ErrInvalidBatch)
	}

	tx, err := readBatchTx(r, "b")
	if err != nil {
		return nil, err
	}

	batch := &Batch{Tx: tx}

	if err := readInputData(r, batch); err != nil {
		return nil, err
	}

	if version == BatchRecordVersionRunes {
		if batch.Runes, err = readRunes(r, len(tx.TxIn)); err != nil {
			return nil, err
		}
	}

	if batch.Bridge, err = readScript(r, "bridging"); err != nil {
		return nil, err
	}

	if batch.Fee, err = readScript(r, "fee"); err != nil {
		return nil, err
	}

	if r.remaining() > 0 {
		if batch.Cancel, err = readBatchTx(r, "cancel_b"); err != nil {
			return nil, err
		}

		if r.remaining() > 0 {
			return nil, fmt.Errorf("%w: %d trailing bytes", ErrInvalidBatch, r.remaining())
		}
	}

	if err := batch.Validate(); err != nil {
		return nil, err
	}

	return batch, nil
}

func readInputData(r *recordReader, batch *Batch) error {
	inputs := len(batch.Tx.TxIn)

	raw, err := r.take(8 * inputs)
	if err != nil {
		return fmt.Errorf("%w: amounts: %w", ErrInvalidBatch, err)
	}

	batch.Amounts = make([]int64, inputs)

	for i := range batch.Amounts {
		a := binary.LittleEndian.Uint64(raw[8*i:])
		if a < 1 || a > maxSatoshi {
			return fmt.Errorf("%w: amount %d of input %d is out of range", ErrInvalidBatch, a, i)
		}

		batch.Amounts[i] = int64(a)
	}

	tags, err := r.take(inputs)
	if err != nil {
		return fmt.Errorf("%w: groups: %w", ErrInvalidBatch, err)
	}

	batch.Groups = make([]InputGroup, inputs)

	for i, tag := range tags {
		if tag != byte(GroupBridging) && tag != byte(GroupFee) {
			return fmt.Errorf("%w: input %d has unknown group tag %d", ErrInvalidBatch, i, tag)
		}

		batch.Groups[i] = InputGroup(tag)
	}

	return nil
}

// readScript reads a scriptPubKey and its leaf and checks that the first is the P2TR output of
// the second (NUMS internal key, one leaf).
func readScript(r *recordReader, name string) (*MultiATaprootScript, error) {
	pkScript, err := r.varBytes(p2trScriptSize, p2trScriptSize)
	if err != nil {
		return nil, fmt.Errorf("%w: %s scriptPubKey: %w", ErrInvalidBatch, name, err)
	}

	leaf, err := r.varBytes(1, maxLeafSize)
	if err != nil {
		return nil, fmt.Errorf("%w: %s leaf: %w", ErrInvalidBatch, name, err)
	}

	script, err := NewMultiATaprootScriptFromLeaf(leaf)
	if err != nil {
		return nil, fmt.Errorf("%w: %s leaf: %w", ErrInvalidBatch, name, err)
	}

	if !bytes.Equal(pkScript, script.pkScript) {
		return nil, fmt.Errorf("%w: %s scriptPubKey is not the P2TR output of its leaf", ErrInvalidBatch, name)
	}

	return script, nil
}

// readBatchTx reads an unsigned no-witness transaction of at most MaxBatchTxSize bytes. The
// version is not checked here (Validate does it), but every length is bounded by the bytes that
// are left, so a claimed count can never cause a large allocation.
func readBatchTx(r *recordReader, name string) (*wire.MsgTx, error) {
	window := &recordReader{data: r.data[r.pos:min(len(r.data), r.pos+MaxBatchTxSize)]}

	tx, err := readTx(window)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrInvalidBatch, name, err)
	}

	r.pos += window.pos

	return tx, nil
}

func readTx(r *recordReader) (*wire.MsgTx, error) {
	version, err := r.take(4)
	if err != nil {
		return nil, err
	}

	tx := wire.NewMsgTx(int32(binary.LittleEndian.Uint32(version))) //nolint:gosec // wraps like Bitcoin's int32 version

	inputs, err := r.count(minTxInputSize)
	if err != nil {
		return nil, fmt.Errorf("inputs: %w", err)
	}

	for range inputs {
		raw, err := r.take(32 + 4)
		if err != nil {
			return nil, err
		}

		var hash chainhash.Hash

		copy(hash[:], raw[:32])

		scriptSig, err := r.compactSize()
		if err != nil || scriptSig != 0 {
			return nil, errors.New("input scriptSig is not empty")
		}

		sequence, err := r.take(4)
		if err != nil {
			return nil, err
		}

		in := wire.NewTxIn(wire.NewOutPoint(&hash, binary.LittleEndian.Uint32(raw[32:])), nil, nil)
		in.Sequence = binary.LittleEndian.Uint32(sequence)
		tx.AddTxIn(in)
	}

	outputs, err := r.count(minTxOutputSize)
	if err != nil {
		return nil, fmt.Errorf("outputs: %w", err)
	}

	for range outputs {
		value, err := r.take(8)
		if err != nil {
			return nil, err
		}

		amount := binary.LittleEndian.Uint64(value)
		if amount > maxSatoshi {
			return nil, fmt.Errorf("output value %d out of range", amount)
		}

		script, err := r.varBytes(0, MaxBatchTxSize)
		if err != nil {
			return nil, err
		}

		tx.AddTxOut(wire.NewTxOut(int64(amount), bytes.Clone(script)))
	}

	lockTime, err := r.take(4)
	if err != nil {
		return nil, err
	}

	tx.LockTime = binary.LittleEndian.Uint32(lockTime)

	return tx, nil
}

// recordReader reads from a byte slice with explicit bounds. It never panics and never reads
// past the end; every failure is an error.
type recordReader struct {
	data []byte
	pos  int
}

var errShort = errors.New("unexpected end of data")

func (r *recordReader) remaining() int {
	return len(r.data) - r.pos
}

func (r *recordReader) take(n int) ([]byte, error) {
	if n < 0 || n > r.remaining() {
		return nil, errShort
	}

	out := r.data[r.pos : r.pos+n]
	r.pos += n

	return out, nil
}

func (r *recordReader) byte() (byte, error) {
	b, err := r.take(1)
	if err != nil {
		return 0, err
	}

	return b[0], nil
}

// compactSize reads a Bitcoin CompactSize and rejects a non-canonical (longer than needed) form.
func (r *recordReader) compactSize() (uint64, error) {
	first, err := r.byte()
	if err != nil {
		return 0, err
	}

	var (
		size  int
		floor uint64
	)

	switch first {
	case 0xfd:
		size, floor = 2, 0xfd
	case 0xfe:
		size, floor = 4, 0x10000
	case 0xff:
		size, floor = 8, 0x100000000
	default:
		return uint64(first), nil
	}

	raw, err := r.take(size)
	if err != nil {
		return 0, err
	}

	var v uint64

	for i := size - 1; i >= 0; i-- {
		v = v<<8 | uint64(raw[i])
	}

	if v < floor {
		return 0, errors.New("non-canonical CompactSize")
	}

	return v, nil
}

// count reads a CompactSize that counts items of at least itemSize bytes and requires at least
// one item and that the bytes left could hold them, which bounds any allocation.
func (r *recordReader) count(itemSize int) (int, error) {
	n, err := r.compactSize()
	if err != nil {
		return 0, err
	}

	if n == 0 || n > uint64(r.remaining()/itemSize) { //nolint:gosec // both are non-negative ints
		return 0, fmt.Errorf("count %d is zero or larger than the data can hold", n)
	}

	return int(n), nil //nolint:gosec // n <= remaining bytes
}

// varBytes reads a CompactSize length within [minLen, maxLen] and that many bytes.
func (r *recordReader) varBytes(minLen, maxLen int) ([]byte, error) {
	n, err := r.compactSize()
	if err != nil {
		return nil, err
	}

	if n < uint64(minLen) || n > uint64(maxLen) { //nolint:gosec // both are non-negative ints
		return nil, fmt.Errorf("length %d outside %d..%d", n, minLen, maxLen)
	}

	return r.take(int(n)) //nolint:gosec // n <= maxLen
}
