package wallet

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"os"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

func TestBatchRoundTrip(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name               string
		n, bridgeIn, feeIn int
		withCancel         bool
	}{
		{name: "4 validators, no cancel", n: 4, bridgeIn: 2, feeIn: 1},
		{name: "4 validators, cancel", n: 4, bridgeIn: 2, feeIn: 1, withCancel: true},
		{name: "7 validators, two fee inputs", n: 7, bridgeIn: 5, feeIn: 2, withCancel: true},
		{name: "20 validators", n: 20, bridgeIn: 1, feeIn: 1, withCancel: true},
		{name: "1 validator", n: 1, bridgeIn: 1, feeIn: 1, withCancel: true},
		{name: "only bridging inputs", n: 4, bridgeIn: 3, feeIn: 0},
		{name: "many inputs", n: 10, bridgeIn: 38, feeIn: 1, withCancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newBatchFixture(t, tc.n, tc.bridgeIn, tc.feeIn, tc.withCancel)

			record, err := EncodeBatch(f.batch)
			require.NoError(t, err)

			require.Equal(t, byte(BatchRecordVersion), record[0])

			got, err := DecodeBatch(record)
			require.NoError(t, err)
			require.Equal(t, f.batch.Amounts, got.Amounts)
			require.Equal(t, f.batch.Groups, got.Groups)
			require.Equal(t, f.batch.Tx.TxHash(), got.Tx.TxHash())
			require.Equal(t, f.batch.Bridge.PkScript(), got.Bridge.PkScript())
			require.Equal(t, f.batch.Fee.Leaf(), got.Fee.Leaf())
			require.Equal(t, tc.withCancel, got.Cancel != nil)

			if tc.withCancel {
				require.Equal(t, f.batch.Cancel.TxHash(), got.Cancel.TxHash())
			}

			again, err := EncodeBatch(got)
			require.NoError(t, err)
			require.Equal(t, record, again, "encoding is canonical")

			hash, err := BatchTxHash(record)
			require.NoError(t, err)
			require.Equal(t, f.batch.Tx.TxHash(), hash, "the batch hash is the txid of b")
		})
	}
}

// The size formula of the format: 1 + |b| + 9 per input + 70 + 2 leaves, plus cancel_b.
func TestEncodeBatchSize(t *testing.T) {
	t.Parallel()

	f := newBatchFixture(t, 7, 3, 1, true)

	record, err := EncodeBatch(f.batch)
	require.NoError(t, err)

	leaf := len(f.batch.Bridge.Leaf())
	want := 1 + f.batch.Tx.SerializeSizeStripped() + 9*len(f.batch.Tx.TxIn) + 70 + 2*(1+leaf) +
		f.batch.Cancel.SerializeSizeStripped()
	require.Equal(t, 34*7+2, leaf)
	require.Len(t, record, want)
}

func TestEncodeBatchRejectsInvalidBatches(t *testing.T) {
	t.Parallel()

	for name, mutate := range map[string]func(b *Batch){
		"wrong tx version":        func(b *Batch) { b.Tx.Version = 2 },
		"signed input":            func(b *Batch) { b.Tx.TxIn[0].SignatureScript = []byte{1} },
		"input with witness":      func(b *Batch) { b.Tx.TxIn[0].Witness = [][]byte{{1}} },
		"no outputs":              func(b *Batch) { b.Tx.TxOut = nil },
		"no inputs":               func(b *Batch) { b.Tx.TxIn, b.Amounts, b.Groups = nil, nil, nil },
		"missing amount":          func(b *Batch) { b.Amounts = b.Amounts[:1] },
		"zero amount":             func(b *Batch) { b.Amounts[0] = 0 },
		"amount above supply":     func(b *Batch) { b.Amounts[1] = 21_000_000*100_000_000 + 1 },
		"missing group":           func(b *Batch) { b.Groups = b.Groups[:1] },
		"unknown group":           func(b *Batch) { b.Groups[0] = 2 },
		"negative output":         func(b *Batch) { b.Tx.TxOut[0].Value = -1 },
		"output above supply":     func(b *Batch) { b.Tx.TxOut[0].Value = 21_000_000*100_000_000 + 1 },
		"nil bridge script":       func(b *Batch) { b.Bridge = nil },
		"zero fee script":         func(b *Batch) { b.Fee = &MultiATaprootScript{} },
		"shared key":              func(b *Batch) { b.Fee = b.Bridge },
		"duplicate outpoint":      func(b *Batch) { b.Tx.TxIn[1].PreviousOutPoint = b.Tx.TxIn[0].PreviousOutPoint },
		"cancel version":          func(b *Batch) { b.Cancel.Version = 2 },
		"cancel is signed":        func(b *Batch) { b.Cancel.TxIn[0].Witness = [][]byte{{1}} },
		"cancel wrong outpoint":   func(b *Batch) { b.Cancel.TxIn[0].PreviousOutPoint.Index++ },
		"cancel extra input":      func(b *Batch) { b.Cancel.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: 9}, nil, nil)) },
		"cancel spends bridging":  func(b *Batch) { b.Cancel.TxIn[0].PreviousOutPoint = b.Tx.TxIn[0].PreviousOutPoint },
		"cancel without outputs":  func(b *Batch) { b.Cancel.TxOut = nil },
		"transaction over 10,000": func(b *Batch) { b.Tx.TxOut[1].PkScript = make([]byte, MaxBatchTxSize) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newBatchFixture(t, 4, 2, 1, true)
			mutate(f.batch)

			_, err := EncodeBatch(f.batch)
			require.ErrorIs(t, err, ErrInvalidBatch)
		})
	}

	_, err := EncodeBatch(nil)
	require.ErrorIs(t, err, ErrInvalidBatch)
}

func TestEncodeBatchRejectsLeafWithKAboveSixteen(t *testing.T) {
	t.Parallel()

	f := newBatchFixture(t, 20, 1, 1, false)

	// k = 17 is a legal script, but the record only has room for OP_1..OP_16
	script, err := NewMultiATaprootScript(f.batch.Bridge.Keys(), 17)
	require.NoError(t, err)

	f.batch.Bridge = script

	_, err = EncodeBatch(f.batch)
	require.ErrorIs(t, err, ErrInvalidBatch)
}

// mutateRecord returns a copy of a valid 4-validator record with its cancel, and its layout.
func baseRecord(t *testing.T) ([]byte, *batchFixture) {
	t.Helper()

	f := newBatchFixture(t, 4, 2, 1, true)

	record, err := EncodeBatch(f.batch)
	require.NoError(t, err)

	return record, f
}

func TestDecodeBatchRejectsEveryTruncation(t *testing.T) {
	t.Parallel()

	record, _ := baseRecord(t)

	// the record without cancel_b is the one valid prefix: a cut inside cancel_b is not
	f := newBatchFixture(t, 4, 2, 1, false)
	noCancel, err := EncodeBatch(f.batch)
	require.NoError(t, err)
	require.Equal(t, noCancel, record[:len(noCancel)])

	_, err = DecodeBatch(noCancel)
	require.NoError(t, err)

	for n := range record {
		if n == len(noCancel) {
			continue
		}

		_, err := DecodeBatch(record[:n])
		require.ErrorIs(t, err, ErrInvalidBatch, "prefix of %d bytes", n)
	}
}

func TestDecodeBatchRejectsMutations(t *testing.T) {
	t.Parallel()

	record, f := baseRecord(t)
	txLen := f.batch.Tx.SerializeSizeStripped()
	inputs := len(f.batch.Tx.TxIn)
	amountsAt := 1 + txLen
	groupsAt := amountsAt + 8*inputs
	scriptsAt := groupsAt + inputs

	flip := func(at int, value byte) []byte {
		out := bytes.Clone(record)
		out[at] = value

		return out
	}

	for name, data := range map[string][]byte{
		"empty":                    {},
		"version 0":                flip(0, 0),
		"version 2":                flip(0, 2),
		"trailing byte":            append(bytes.Clone(record), 0),
		"trailing byte, no cancel": append(bytes.Clone(record[:len(record)-f.batch.Cancel.SerializeSizeStripped()]), 0),
		"b version 2":              flip(1, 2),
		"zero amount":              append(append(bytes.Clone(record[:amountsAt]), make([]byte, 8)...), record[amountsAt+8:]...),
		"group tag 2":              flip(groupsAt, 2),
		"scriptPubKey length":      flip(scriptsAt, 0x21),
		"scriptPubKey wrong key":   flip(scriptsAt+5, record[scriptsAt+5]^1),
		"leaf CompactSize 0xfd":    nonCanonicalLeafLength(record, scriptsAt),
		"leaf wrong opcode":        flip(scriptsAt+1+34+1+34+33, 0xac),
		"leaf OP_k too large":      flip(scriptsAt+1+34+1+4*34, 0x61),
		"leaf k as OP_0":           flip(scriptsAt+1+34+1+4*34, 0x00),
		"leaf bad ending":          flip(scriptsAt+1+34+1+4*34+1, 0x9d),
		"input scriptSig":          flip(1+4+1+32+4, 1),
	} {
		_, err := DecodeBatch(data)
		require.ErrorIs(t, err, ErrInvalidBatch, name)
	}
}

func nonCanonicalLeafLength(record []byte, scriptsAt int) []byte {
	lengthAt := scriptsAt + 1 + 34

	out := append([]byte(nil), record[:lengthAt]...)
	out = append(out, 0xfd, record[lengthAt], 0x00)

	return append(out, record[lengthAt+1:]...)
}

func TestDecodeBatchRejectsUnsortedAndSharedKeys(t *testing.T) {
	t.Parallel()

	record, f := baseRecord(t)

	txLen := f.batch.Tx.SerializeSizeStripped()
	inputs := len(f.batch.Tx.TxIn)
	scriptsAt := 1 + txLen + 9*inputs
	bridgeLeafAt := scriptsAt + 1 + 34 + 1

	// swap the first two keys of the bridging leaf: same size, keys valid, order wrong
	unsorted := bytes.Clone(record)
	first, second := bridgeLeafAt+1, bridgeLeafAt+34+1

	copy(unsorted[first:first+32], record[second:second+32])
	copy(unsorted[second:second+32], record[first:first+32])

	_, err := DecodeBatch(unsorted)
	require.ErrorIs(t, err, ErrInvalidBatch)

	// a batch whose fee script is the bridging script shares every key
	f.batch.Fee = f.batch.Bridge
	f.batch.Cancel = nil

	require.ErrorIs(t, f.batch.Validate(), ErrInvalidBatch)
}

func TestDecodeBatchRejectsOversizeClaims(t *testing.T) {
	t.Parallel()

	// the input count claims 4 billion inputs; nothing is allocated for it
	record := []byte{BatchRecordVersion, 3, 0, 0, 0, 0xfe, 0xff, 0xff, 0xff, 0xff}

	_, err := DecodeBatch(record)
	require.ErrorIs(t, err, ErrInvalidBatch)

	record = []byte{BatchRecordVersion, 3, 0, 0, 0, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	_, err = DecodeBatch(record)
	require.ErrorIs(t, err, ErrInvalidBatch)
}

func TestDecodeBatchAcceptsTxOfExactlyMaxSize(t *testing.T) {
	t.Parallel()

	f := newBatchFixture(t, 4, 2, 1, false)

	// a script of 9,900 bytes or more has a 3-byte CompactSize length, 1 byte more than the
	// 2-byte script it replaces; the lengths below leave the transaction at exactly the maximum
	base := f.batch.Tx.SerializeSizeStripped() - len(f.batch.Tx.TxOut[1].PkScript) - 1
	f.batch.Tx.TxOut[1].PkScript = make([]byte, MaxBatchTxSize-base-3)
	require.Equal(t, MaxBatchTxSize, f.batch.Tx.SerializeSizeStripped())

	record, err := EncodeBatch(f.batch)
	require.NoError(t, err)

	got, err := DecodeBatch(record)
	require.NoError(t, err)
	require.Equal(t, f.batch.Tx.TxHash(), got.Tx.TxHash())

	f.batch.Tx.TxOut[1].PkScript = append(f.batch.Tx.TxOut[1].PkScript, 0)

	_, err = EncodeBatch(f.batch)
	require.ErrorIs(t, err, ErrInvalidBatch)
}

func TestRecordReaderCompactSize(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		in   []byte
		want uint64
		ok   bool
	}{
		{"zero", []byte{0}, 0, true},
		{"252", []byte{0xfc}, 252, true},
		{"253", []byte{0xfd, 0xfd, 0}, 253, true},
		{"65535", []byte{0xfd, 0xff, 0xff}, 0xffff, true},
		{"65536", []byte{0xfe, 0, 0, 1, 0}, 0x10000, true},
		{"2^32", []byte{0xff, 0, 0, 0, 0, 1, 0, 0, 0}, 1 << 32, true},
		{"252 in 3 bytes", []byte{0xfd, 0xfc, 0}, 0, false},
		{"65535 in 5 bytes", []byte{0xfe, 0xff, 0xff, 0, 0}, 0, false},
		{"2^32-1 in 9 bytes", []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0, 0, 0, 0}, 0, false},
		{"truncated", []byte{0xfd, 1}, 0, false},
		{"empty", nil, 0, false},
	} {
		got, err := (&recordReader{data: tc.in}).compactSize()
		if !tc.ok {
			require.Error(t, err, tc.name)

			continue
		}

		require.NoError(t, err, tc.name)
		require.Equal(t, tc.want, got, tc.name)
	}
}

func TestNewMultiATaprootScriptFromLeaf(t *testing.T) {
	t.Parallel()

	f := newBatchFixture(t, 7, 1, 1, false)
	leaf := f.batch.Bridge.Leaf()

	got, err := NewMultiATaprootScriptFromLeaf(leaf)
	require.NoError(t, err)
	require.Equal(t, f.batch.Bridge.PkScript(), got.PkScript())
	require.Equal(t, 5, got.K())
	require.Equal(t, f.batch.Bridge.Keys(), got.Keys())

	bad := map[string][]byte{
		"empty":             nil,
		"one byte short":    leaf[:len(leaf)-1],
		"no ending":         leaf[:len(leaf)-2],
		"trailing byte":     append(bytes.Clone(leaf), 0x51),
		"k = 0":             append(bytes.Clone(leaf[:len(leaf)-2]), 0x00, 0x9c),
		"k above n":         append(bytes.Clone(leaf[:len(leaf)-2]), 0x58, 0x9c),
		"CHECKSIGVERIFY":    append(bytes.Clone(leaf[:len(leaf)-1]), 0x9d),
		"key not on curve":  append(append([]byte{0x20}, bytes.Repeat([]byte{0xff}, 32)...), append([]byte{0xac}, leaf[34:]...)...),
		"first op is ADD":   append(append(bytes.Clone(leaf[:33]), 0xba), leaf[34:]...),
		"later op is CHECK": append(append(bytes.Clone(leaf[:67]), 0xac), leaf[68:]...),
	}

	for name, data := range bad {
		_, err := NewMultiATaprootScriptFromLeaf(data)
		require.Error(t, err, name)
	}
}

// batchVector is one entry of testdata/batch-record-v1-vectors.json.
type batchVector struct {
	Name         string   `json:"name"`
	N            int      `json:"n"`
	K            int      `json:"k"`
	BridgingSPK  string   `json:"bridging_spk"`
	FeeSPK       string   `json:"fee_spk"`
	RecordHex    string   `json:"record_hex"`
	RecordBytes  int      `json:"record_bytes"`
	BatchTxid    string   `json:"batch_txid"`
	CancelTxid   string   `json:"cancel_txid"`
	BatchHashes  []string `json:"batch_sighashes"`
	CancelHashes []string `json:"cancel_sighashes"`
	Keys         []struct {
		PaymentPriv  string `json:"payment_priv"`
		PaymentXOnly string `json:"payment_xonly"`
		FeePriv      string `json:"fee_priv"`
		FeeXOnly     string `json:"fee_xonly"`
	} `json:"keys"`
	Witnesses []struct {
		Validator int    `json:"validator"`
		XOnlyKey  string `json:"xonly_key"`
		Field     string `json:"signed_batch_field"`
		Hex       string `json:"witness_hex"`
	} `json:"witnesses"`
}

type invalidBatchVector struct {
	Name       string `json:"name"`
	RecordHex  string `json:"record_hex"`
	WitnessHex string `json:"witness_hex"`
	XOnlyKey   string `json:"xonly_key"`
}

type batchVectorFile struct {
	AuxRand string               `json:"bip340_aux_rand"`
	Valid   []batchVector        `json:"valid"`
	Invalid []invalidBatchVector `json:"invalid"`
}

func loadBatchVectors(tb testing.TB) *batchVectorFile {
	tb.Helper()

	data, err := os.ReadFile("testdata/batch-record-v1-vectors.json")
	require.NoError(tb, err)

	var file batchVectorFile

	require.NoError(tb, json.Unmarshal(data, &file))
	require.Len(tb, file.Valid, 3)
	require.Len(tb, file.Invalid, 11)

	return &file
}

func TestBatchVectorsRecordAndHashes(t *testing.T) {
	t.Parallel()

	for _, v := range loadBatchVectors(t).Valid {
		t.Run(v.Name, func(t *testing.T) {
			t.Parallel()

			record := mustHex(t, v.RecordHex)
			require.Len(t, record, v.RecordBytes)

			batch, err := DecodeBatch(record)
			require.NoError(t, err)

			// the decoded scripts are the ones the wallet builds from the vector's keys
			bridgeKeys := make([]XOnlyPubKey, v.N)
			feeKeys := make([]XOnlyPubKey, v.N)

			for i, k := range v.Keys {
				bridgeKeys[i], err = ParseXOnlyPubKeyHex(k.PaymentXOnly)
				require.NoError(t, err)

				feeKeys[i], err = ParseXOnlyPubKeyHex(k.FeeXOnly)
				require.NoError(t, err)
			}

			bridge, err := NewBridgeMultiATaprootScript(bridgeKeys)
			require.NoError(t, err)

			fee, err := NewBridgeMultiATaprootScript(feeKeys)
			require.NoError(t, err)
			require.Equal(t, v.K, bridge.K())
			require.Equal(t, mustHex(t, v.BridgingSPK), bridge.PkScript())
			require.Equal(t, mustHex(t, v.FeeSPK), fee.PkScript())
			require.Equal(t, bridge.Leaf(), batch.Bridge.Leaf())
			require.Equal(t, fee.Leaf(), batch.Fee.Leaf())

			// encoding the decoded batch reproduces the vector byte for byte
			again, err := EncodeBatch(batch)
			require.NoError(t, err)
			require.Equal(t, record, again)

			// a batch rebuilt from parts encodes to the same bytes
			rebuilt, err := EncodeBatch(&Batch{
				Tx: batch.Tx.Copy(), Amounts: batch.Amounts, Groups: batch.Groups,
				Bridge: bridge, Fee: fee, Cancel: batch.Cancel.Copy(),
			})
			require.NoError(t, err)
			require.Equal(t, record, rebuilt)

			require.Equal(t, v.BatchTxid, batch.TxHash().String())
			require.Equal(t, v.CancelTxid, batch.Cancel.TxHash().String())

			hashers, err := newBatchHashers(batch)
			require.NoError(t, err)

			wantHashes := append(append([]string{}, v.BatchHashes...), v.CancelHashes...)
			require.Len(t, wantHashes, len(batch.Tx.TxIn)+len(batch.Cancel.TxIn))

			for index, want := range wantHashes {
				hasher, local, script := hashers.target(index)

				got, err := hasher.SigHash(local, script)
				require.NoError(t, err)
				require.Equal(t, want, hexOf(got[:]), "sighash of combined index %d", index)
			}
		})
	}
}

// The signatures of the vectors use aux_rand = 32 zero bytes, so signing the vector's sighashes
// with the vector's keys must give exactly the listed witnesses.
func TestBatchVectorsWitnessesAreReproduced(t *testing.T) {
	t.Parallel()

	file := loadBatchVectors(t)
	require.Equal(t, hexOf(make([]byte, 32)), file.AuxRand)

	for _, v := range file.Valid {
		t.Run(v.Name, func(t *testing.T) {
			t.Parallel()

			batch, err := DecodeBatch(mustHex(t, v.RecordHex))
			require.NoError(t, err)

			hashers, err := newBatchHashers(batch)
			require.NoError(t, err)

			require.Len(t, v.Witnesses, 2*v.N)

			for _, entry := range v.Witnesses {
				k := v.Keys[entry.Validator]
				priv, group := k.PaymentPriv, GroupBridging

				if entry.Field == "feeSignature" {
					priv, group = k.FeePriv, GroupFee
				}

				key, err := NewKeyFromHex(priv)
				require.NoError(t, err)

				want := &BitcoinKeyWitness{PubKey: key.PublicKey()}

				for _, index := range hashers.groupIndexes(group) {
					hasher, local, script := hashers.target(index)

					digest, err := hasher.SigHash(local, script)
					require.NoError(t, err)

					sig, err := key.signHash(digest, [32]byte{})
					require.NoError(t, err)

					item := InputSignature{InputIndex: uint16(index)}
					copy(item.Signature[:], sig)

					want.Signatures = append(want.Signatures, item)
				}

				encoded, err := want.Encode()
				require.NoError(t, err)
				require.Equal(t, entry.Hex, hexOf(encoded), "validator %d %s", entry.Validator, entry.Field)

				// and the listed bytes decode to the same witness and verify
				decoded, err := DecodeBitcoinKeyWitness(mustHex(t, entry.Hex))
				require.NoError(t, err)
				require.Equal(t, want, decoded)
				require.NoError(t, VerifyBatchWitness(mustHex(t, v.RecordHex), mustHex(t, entry.Hex), decoded.PubKey))
			}
		})
	}
}

func TestBatchVectorsAssembleAndExecute(t *testing.T) {
	t.Parallel()

	for _, v := range loadBatchVectors(t).Valid {
		t.Run(v.Name, func(t *testing.T) {
			t.Parallel()

			batch, err := DecodeBatch(mustHex(t, v.RecordHex))
			require.NoError(t, err)

			all := make([]*BitcoinKeyWitness, 0, len(v.Witnesses))

			for _, entry := range v.Witnesses {
				w, err := DecodeBitcoinKeyWitness(mustHex(t, entry.Hex))
				require.NoError(t, err)

				all = append(all, w)
			}

			b, err := AssembleTxWitnesses(batch, all)
			require.NoError(t, err)

			cancel, err := AssembleCancelWitnesses(batch, all)
			require.NoError(t, err)

			requireBatchValid(t, batch, b, cancel)
			require.Equal(t, v.BatchTxid, b.TxHash().String(), "a witness does not change the txid")
			require.Equal(t, v.CancelTxid, cancel.TxHash().String())

			for _, in := range b.TxIn {
				require.Equal(t, v.K, signatureCount(in.Witness))
			}
		})
	}
}

func TestBatchVectorsInvalidCases(t *testing.T) {
	t.Parallel()

	want := map[string]string{
		"version-2":                 "unsupported record version",
		"trailing-byte":             "trailing bytes",
		"group-tag-2":               "unknown group tag 2",
		"amount-changed":            "signature 0 (input 0)",
		"cancel-truncated":          "cancel_b",
		"wrong-registered-key":      "not the registered key",
		"missing-cancel-signature":  "1 signatures, the fee group has 2 inputs",
		"indexes-not-ascending":     "signature 0 has input index 3, want 2",
		"cancel-sig-on-b-index":     "signature 0 (input 2)",
		"tampered-signature":        "signature 0 (input 0)",
		"cancel-spends-other-input": "cancel_b input 0 is not b's fee input 0",
	}

	for _, c := range loadBatchVectors(t).Invalid {
		t.Run(c.Name, func(t *testing.T) {
			t.Parallel()

			key, err := ParseXOnlyPubKeyHex(c.XOnlyKey)
			require.NoError(t, err)

			err = VerifyBatchWitness(mustHex(t, c.RecordHex), mustHex(t, c.WitnessHex), key)
			require.Error(t, err)
			require.ErrorContains(t, err, want[c.Name])
		})
	}
}

func TestBatchTxHashIsTheTxid(t *testing.T) {
	t.Parallel()

	f := newBatchFixture(t, 4, 2, 1, true)

	var buf bytes.Buffer

	require.NoError(t, f.batch.Tx.SerializeNoWitness(&buf))

	want := chainhash.DoubleHashH(buf.Bytes())
	require.Equal(t, want, f.batch.TxHash())

	// the version field is the first four bytes of the serialization
	require.EqualValues(t, BatchTxVersion, binary.LittleEndian.Uint32(buf.Bytes()))
}
