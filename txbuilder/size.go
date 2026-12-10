package txbuilder

import (
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// Weight units of the parts of a transaction. A virtual size is weight / 4, rounded up.
const (
	weightPerByte = 4
	// overheadWeight covers version (4), locktime (4), and the input and output counts (1 each),
	// all non-witness bytes.
	overheadWeight = (4 + 4 + 1 + 1) * weightPerByte
	// segwitMarkerWeight is the marker and flag bytes, present when any input has a witness.
	segwitMarkerWeight = 2
	// txInBaseWeight is outpoint (36), empty scriptSig length (1) and sequence (4).
	txInBaseWeight = (36 + 1 + 4) * weightPerByte
	// MaxStandardVSize is the largest virtual size a standard transaction may have
	// (MAX_STANDARD_TX_WEIGHT / 4).
	MaxStandardVSize = 100_000
	// dustRelayFeeSatPerVB is Bitcoin Core's default dust relay fee rate, 3 sat/vB.
	dustRelayFeeSatPerVB = 3
	// spendVSize* are the vbytes a dust check assumes for spending an output (Core's
	// GetDustThreshold): 67 for a witness output, 148 otherwise.
	spendVSizeWitness    = 67
	spendVSizeNonWitness = 148
)

// ErrUnsupportedScript is returned for an input script whose spending size cannot be estimated.
var ErrUnsupportedScript = errors.New("unsupported input script")

// inputWeight returns the weight of an input with its signature data and whether the input
// has a witness. The estimates assume the usual single-key spend:
//
//   - P2WPKH: 72-byte ECDSA signature (worst case) and a 33-byte key, 68 vB
//   - P2TR: key-path spend with a 64-byte Schnorr signature (default sighash), 57.5 vB
//   - P2PKH: scriptSig with signature and compressed key, 148 vB
//   - P2SH: taken to wrap a P2WPKH (the common "nested segwit" wallet), 91 vB
func inputWeight(pkScript []byte) (weight int, witness bool, err error) {
	switch {
	case txscript.IsPayToWitnessPubKeyHash(pkScript):
		// witness: item count 1 + sig (1+72) + key (1+33)
		return txInBaseWeight + 1 + 73 + 34, true, nil
	case txscript.IsPayToTaproot(pkScript):
		// witness: item count 1 + sig (1+64)
		return txInBaseWeight + 1 + 65, true, nil
	case txscript.IsPayToPubKeyHash(pkScript):
		// scriptSig: push of a 72-byte signature (73) and of a 33-byte key (34), 148 bytes in all
		return 148 * weightPerByte, false, nil
	case txscript.IsPayToScriptHash(pkScript):
		// scriptSig: push of the 22-byte redeem script (23); witness as P2WPKH
		return txInBaseWeight + 23*weightPerByte + 1 + 73 + 34, true, nil
	default:
		return 0, false, fmt.Errorf("%w: %x", ErrUnsupportedScript, pkScript)
	}
}

// OutputVSize is the virtual size of an output with the given script: value (8), script
// length and the script. It is exact, as outputs carry no witness.
func OutputVSize(pkScript []byte) int {
	return 8 + wire.VarIntSerializeSize(uint64(len(pkScript))) + len(pkScript)
}

// sizer adds up the weight of a transaction as inputs are added, so the size of each
// candidate transaction costs O(1) instead of a pass over all inputs.
type sizer struct {
	inWeight  int
	outWeight int
	nIn, nOut int
	witness   bool
}

func newSizer(outScripts [][]byte) *sizer {
	s := &sizer{nOut: len(outScripts)}
	for _, o := range outScripts {
		s.outWeight += OutputVSize(o) * weightPerByte
	}

	return s
}

func (s *sizer) addInput(pkScript []byte) error {
	w, witness, err := inputWeight(pkScript)
	if err != nil {
		return err
	}

	s.inWeight += w
	s.nIn++
	s.witness = s.witness || witness

	return nil
}

// addAnchorInput adds an input spending a pay-to-anchor output: it carries no signature, only
// the empty witness stack (one byte, the item count 0), and it makes the transaction segwit.
func (s *sizer) addAnchorInput() {
	s.inWeight += txInBaseWeight + 1
	s.nIn++
	s.witness = true
}

// vsize returns the estimated virtual size of the transaction with the inputs added so far,
// its outputs and, when extraOut is not nil, one more output.
func (s *sizer) vsize(extraOut []byte) int {
	nOut, outWeight := s.nOut, s.outWeight
	if extraOut != nil {
		nOut++

		outWeight += OutputVSize(extraOut) * weightPerByte
	}

	// overheadWeight assumes one-byte input and output counts
	//nolint:gosec // counts are not negative
	weight := overheadWeight + s.inWeight + outWeight +
		(wire.VarIntSerializeSize(uint64(s.nIn))-1+wire.VarIntSerializeSize(uint64(nOut))-1)*weightPerByte
	if s.witness {
		weight += segwitMarkerWeight
	}

	return (weight + weightPerByte - 1) / weightPerByte
}

// IsOpReturn reports whether the script is a data carrier output (it starts with OP_RETURN).
func IsOpReturn(pkScript []byte) bool {
	return len(pkScript) > 0 && pkScript[0] == txscript.OP_RETURN
}

// DustThreshold returns the smallest value, in satoshis, a standard node relays for an output
// with the given script (Bitcoin Core's formula with the default dust relay fee of 3 sat/vB:
// 294 for P2WPKH, 330 for P2TR, 546 for P2PKH). A data carrier output is unspendable and has
// no dust limit, so 0 is returned.
func DustThreshold(pkScript []byte) int64 {
	if IsOpReturn(pkScript) {
		return 0
	}

	spend := spendVSizeNonWitness
	if isWitnessProgram(pkScript) {
		spend = spendVSizeWitness
	}

	return int64(OutputVSize(pkScript)+spend) * dustRelayFeeSatPerVB
}

func isWitnessProgram(pkScript []byte) bool {
	return txscript.IsPayToWitnessPubKeyHash(pkScript) ||
		txscript.IsPayToWitnessScriptHash(pkScript) ||
		txscript.IsPayToTaproot(pkScript) ||
		isFutureWitnessProgram(pkScript)
}
