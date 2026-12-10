package wallet

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/txscript/v2"
)

const (
	// MaxMultiSigKeys is the largest supported validator count of a multisig script.
	MaxMultiSigKeys = 20

	// NUMSPointHex is the BIP341 "nothing up my sleeve" x-only point H, whose discrete log
	// nobody knows. It is the internal key of the bridge scripts, so they have no key path.
	NUMSPointHex = "50929b74c1a04954b78b4b6035e97a5e078a5a0f28ec96d547bfee9ace803ac0"
)

var numsPoint = sync.OnceValues(func() (*btcec.PublicKey, error) {
	b, err := hex.DecodeString(NUMSPointHex)
	if err != nil {
		return nil, fmt.Errorf("decode NUMS point: %w", err)
	}

	pk, err := schnorr.ParsePubKey(b)
	if err != nil {
		return nil, fmt.Errorf("parse NUMS point: %w", err)
	}

	return pk, nil
})

// Threshold returns the quorum k = floor(2n/3) + 1 for n validators. It must equal the
// quorum the validator contracts compute for the same set.
func Threshold(n int) int {
	return 2*n/3 + 1
}

// MultiATaprootScript is a Taproot output with the BIP341 NUMS internal key and one
// tapscript leaf, multi_a(k, keys...):
//
//	<k1> OP_CHECKSIG <k2> OP_CHECKSIGADD ... <kn> OP_CHECKSIGADD <k> OP_NUMEQUAL
//
// with the keys sorted lexicographically. Build it with NewMultiATaprootScript.
type MultiATaprootScript struct {
	k          int
	keys       []XOnlyPubKey
	leaf       []byte
	tapLeaf    txscript.TapLeaf
	controlBlk []byte
	pkScript   []byte
	outputKey  XOnlyPubKey
}

// NewBridgeMultiATaprootScript builds the bridge script over the validators' keys with the
// quorum Threshold(len(keys)); use it for the bridging and the fee address, so no caller
// computes k on its own.
func NewBridgeMultiATaprootScript(keys []XOnlyPubKey) (*MultiATaprootScript, error) {
	return NewMultiATaprootScript(keys, Threshold(len(keys)))
}

// NewMultiATaprootScript builds the script for k-of-n over the x-only keys, in any order.
// It rejects an empty set, more than MaxMultiSigKeys keys, duplicate or invalid keys, and k
// outside 1..n.
func NewMultiATaprootScript(keys []XOnlyPubKey, k int) (*MultiATaprootScript, error) {
	n := len(keys)

	switch {
	case n == 0:
		return nil, errors.New("no keys")
	case n > MaxMultiSigKeys:
		return nil, fmt.Errorf("%d keys exceed the maximum of %d", n, MaxMultiSigKeys)
	case k < 1 || k > n:
		return nil, fmt.Errorf("threshold %d out of range 1..%d", k, n)
	}

	sorted := slices.Clone(keys)

	slices.SortFunc(sorted, func(a, b XOnlyPubKey) int { return bytes.Compare(a[:], b[:]) })

	for i, key := range sorted {
		if i > 0 && sorted[i-1] == key {
			return nil, fmt.Errorf("duplicate key %s", key)
		}

		if _, err := key.parse(); err != nil {
			return nil, fmt.Errorf("key %s: %w", key, err)
		}
	}

	builder := txscript.NewScriptBuilder()

	for i, key := range sorted {
		builder.AddData(key[:])

		if i == 0 {
			builder.AddOp(txscript.OP_CHECKSIG)
		} else {
			builder.AddOp(txscript.OP_CHECKSIGADD)
		}
	}

	builder.AddInt64(int64(k)).AddOp(txscript.OP_NUMEQUAL)

	leaf, err := builder.Script()
	if err != nil {
		return nil, fmt.Errorf("build multi_a script: %w", err)
	}

	internal, err := numsPoint()
	if err != nil {
		return nil, err
	}

	tapLeaf := txscript.NewBaseTapLeaf(leaf)
	tree := txscript.AssembleTaprootScriptTree(tapLeaf)
	root := tree.RootNode.TapHash()
	output := txscript.ComputeTaprootOutputKey(internal, root[:])

	controlBlock := tree.LeafMerkleProofs[0].ToControlBlock(internal)

	controlBytes, err := controlBlock.ToBytes()
	if err != nil {
		return nil, fmt.Errorf("serialize control block: %w", err)
	}

	s := &MultiATaprootScript{
		k:          k,
		keys:       sorted,
		leaf:       leaf,
		tapLeaf:    tapLeaf,
		controlBlk: controlBytes,
	}

	copy(s.outputKey[:], schnorr.SerializePubKey(output))
	s.pkScript = P2TRPkScript(s.outputKey)

	return s, nil
}

// clone returns a copy that shares no memory with s.
func (s *MultiATaprootScript) clone() *MultiATaprootScript {
	c := *s
	c.keys = slices.Clone(s.keys)
	c.leaf = slices.Clone(s.leaf)
	c.tapLeaf = txscript.NewBaseTapLeaf(c.leaf)
	c.controlBlk = slices.Clone(s.controlBlk)
	c.pkScript = slices.Clone(s.pkScript)

	return &c
}

// K returns the signature threshold.
func (s *MultiATaprootScript) K() int { return s.k }

// N returns the number of keys.
func (s *MultiATaprootScript) N() int { return len(s.keys) }

// Keys returns the sorted keys.
func (s *MultiATaprootScript) Keys() []XOnlyPubKey { return slices.Clone(s.keys) }

// Leaf returns the tapscript of the single leaf.
func (s *MultiATaprootScript) Leaf() []byte { return slices.Clone(s.leaf) }

// LeafHash returns the BIP341 TapLeaf hash of the leaf (leaf version 0xc0).
func (s *MultiATaprootScript) LeafHash() [32]byte {
	return s.tapLeaf.TapHash()
}

// ControlBlock returns the serialized control block that proves the leaf: the leaf version
// with the output key parity, the internal key, and no merkle path (a single leaf).
func (s *MultiATaprootScript) ControlBlock() []byte { return slices.Clone(s.controlBlk) }

// OutputKey returns the tweaked x-only output key, the witness program of the address.
func (s *MultiATaprootScript) OutputKey() XOnlyPubKey { return s.outputKey }

// PkScript returns the scriptPubKey: OP_1 <32-byte output key>.
func (s *MultiATaprootScript) PkScript() []byte {
	return slices.Clone(s.pkScript)
}

// Descriptor returns the Bitcoin Core output descriptor tr(NUMS,multi_a(k,keys...)) without a
// checksum.
func (s *MultiATaprootScript) Descriptor() string {
	hexKeys := make([]string, len(s.keys))
	for i, key := range s.keys {
		hexKeys[i] = key.String()
	}

	return fmt.Sprintf("tr(%s,multi_a(%d,%s))", NUMSPointHex, s.k, strings.Join(hexKeys, ","))
}

// KeyIndex returns the position of key in the sorted key list, or -1 when it is not part of
// the script.
func (s *MultiATaprootScript) KeyIndex(key XOnlyPubKey) int {
	return slices.Index(s.keys, key)
}

// Witness assembles the witness stack of a script-path spend from exactly k signatures, keyed
// by the position of the signer in Keys (the sorted key list, not the validator order; see
// KeyIndex). Signatures must be 64 bytes (SIGHASH_DEFAULT), but they are NOT verified: callers
// must check them (SigHasher.Verify) before assembling. The stack
// holds one item per key in reverse key order (empty for keys that did not sign), then the
// leaf script and the control block, as multi_a pops the first key's signature last.
func (s *MultiATaprootScript) Witness(sigs map[int][]byte) ([][]byte, error) {
	if len(sigs) != s.k {
		return nil, fmt.Errorf("need exactly %d signatures, got %d", s.k, len(sigs))
	}

	for i := range sigs {
		if i < 0 || i >= len(s.keys) {
			return nil, fmt.Errorf("signature index %d out of range 0..%d", i, len(s.keys)-1)
		}
	}

	stack := make([][]byte, 0, len(s.keys)+2)

	for i := len(s.keys) - 1; i >= 0; i-- {
		sig, ok := sigs[i]

		switch {
		case !ok:
			stack = append(stack, []byte{})
		case len(sig) != SignatureSize:
			return nil, fmt.Errorf("signature %d must be %d bytes, got %d", i, SignatureSize, len(sig))
		default:
			stack = append(stack, slices.Clone(sig))
		}
	}

	return append(stack, s.Leaf(), s.ControlBlock()), nil
}

// NewMultiATaprootScriptFromLeaf parses a multi_a leaf script back into its script. It accepts
// exactly the leaf NewMultiATaprootScript builds:
//
//	0x20 <x0> OP_CHECKSIG (0x20 <xi> OP_CHECKSIGADD)* OP_k OP_NUMEQUAL
//
// with 1 to MaxMultiSigKeys valid, strictly ascending x-only keys and k in OP_1..OP_16 with
// k <= n. Anything else, including a non-minimal encoding, is an error.
func NewMultiATaprootScriptFromLeaf(leaf []byte) (*MultiATaprootScript, error) {
	const keyItemSize = XOnlyPubKeySize + 2 // push opcode, key, CHECKSIG or CHECKSIGADD

	if len(leaf) < keyItemSize+2 || (len(leaf)-2)%keyItemSize != 0 {
		return nil, fmt.Errorf("multi_a leaf has an invalid length of %d bytes", len(leaf))
	}

	n := (len(leaf) - 2) / keyItemSize
	if n > MaxMultiSigKeys {
		return nil, fmt.Errorf("multi_a leaf has %d keys, the maximum is %d", n, MaxMultiSigKeys)
	}

	keys := make([]XOnlyPubKey, n)

	for i := range keys {
		item := leaf[i*keyItemSize : (i+1)*keyItemSize]

		wantOp := byte(txscript.OP_CHECKSIGADD)
		if i == 0 {
			wantOp = txscript.OP_CHECKSIG
		}

		if item[0] != txscript.OP_DATA_32 || item[keyItemSize-1] != wantOp {
			return nil, fmt.Errorf("multi_a leaf: malformed item %d", i)
		}

		copy(keys[i][:], item[1:1+XOnlyPubKeySize])
	}

	tail := leaf[n*keyItemSize:]
	if tail[0] < txscript.OP_1 || tail[0] > txscript.OP_16 || tail[1] != txscript.OP_NUMEQUAL {
		return nil, errors.New("multi_a leaf: not ended by OP_1..OP_16 OP_NUMEQUAL")
	}

	script, err := NewMultiATaprootScript(keys, int(tail[0]-txscript.OP_1)+1)
	if err != nil {
		return nil, fmt.Errorf("multi_a leaf: %w", err)
	}

	if !bytes.Equal(script.leaf, leaf) {
		return nil, errors.New("multi_a leaf: keys are not in strictly ascending order")
	}

	return script, nil
}
