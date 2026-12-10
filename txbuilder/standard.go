package txbuilder

import (
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/txscript/v2"
)

// ErrNonStandardScript means a receiver script is not of a type Bitcoin Core relays as a
// payment output: one such output makes the whole transaction non-standard.
var ErrNonStandardScript = errors.New("non-standard output script")

// ScriptClass is the standard output type of a scriptPubKey.
type ScriptClass int

// The output types a payout may pay to. ClassNonStandard covers everything else: P2PK, bare
// multisig, data carriers, witness version 0 programs of another length, unparsable scripts.
const (
	ClassNonStandard ScriptClass = iota
	ClassP2PKH
	ClassP2SH
	ClassP2WPKH
	ClassP2WSH
	ClassP2TR
	// ClassWitnessUnknown is a witness program of version 1 to 16 that is not P2TR (a future
	// version, or a version 1 program that is not 32 bytes).
	ClassWitnessUnknown
)

// String returns the usual name of the class.
func (c ScriptClass) String() string {
	switch c {
	case ClassP2PKH:
		return "P2PKH"
	case ClassP2SH:
		return "P2SH"
	case ClassP2WPKH:
		return "P2WPKH"
	case ClassP2WSH:
		return "P2WSH"
	case ClassP2TR:
		return "P2TR"
	case ClassWitnessUnknown:
		return "witness-unknown"
	default:
		return "non-standard"
	}
}

// Witness program limits of BIP141: a push of 2 to 40 bytes after the version opcode.
const (
	minWitnessProgram = 2
	maxWitnessProgram = 40
)

// ClassifyScript returns the standard class of a scriptPubKey, or ClassNonStandard.
func ClassifyScript(pkScript []byte) ScriptClass {
	switch {
	case txscript.IsPayToPubKeyHash(pkScript):
		return ClassP2PKH
	case txscript.IsPayToScriptHash(pkScript):
		return ClassP2SH
	case txscript.IsPayToWitnessPubKeyHash(pkScript):
		return ClassP2WPKH
	case txscript.IsPayToWitnessScriptHash(pkScript):
		return ClassP2WSH
	case txscript.IsPayToTaproot(pkScript):
		return ClassP2TR
	case isFutureWitnessProgram(pkScript):
		return ClassWitnessUnknown
	default:
		return ClassNonStandard
	}
}

// isFutureWitnessProgram reports whether the script is OP_1..OP_16 followed by one direct push
// of 2 to 40 bytes and nothing else. Version 0 is not included: its programs are only valid as
// P2WPKH and P2WSH, which ClassifyScript checks first.
func isFutureWitnessProgram(pkScript []byte) bool {
	if len(pkScript) < 2+minWitnessProgram || len(pkScript) > 2+maxWitnessProgram {
		return false
	}

	version := pkScript[0]
	if version < txscript.OP_1 || version > txscript.OP_16 {
		return false
	}

	return int(pkScript[1]) == len(pkScript)-2
}

// ValidateOutput checks a payment output the way relay policy does: the script must be a
// standard type (P2PKH, P2SH, P2WPKH, P2WSH, P2TR or a future witness version) and the value
// must reach the dust limit of its class at the default dust relay fee of 3 sat/vB (546, 540,
// 294, 330 and 330 sat; 240 to 480 for future versions, by program size). The pay-to-anchor
// script is a future witness version but never a payment: it is refused. It returns an error
// wrapping ErrNonStandardScript or ErrDustOutput. The batch builder applies it to every
// receiver and the oracle applies it when it validates a request, so both agree.
func ValidateOutput(pkScript []byte, value int64) error {
	class := ClassifyScript(pkScript)
	if class == ClassNonStandard {
		return fmt.Errorf("%w: %x", ErrNonStandardScript, pkScript)
	}

	if IsAnchorScript(pkScript) {
		return fmt.Errorf("%w: the pay-to-anchor script is not a payment output", ErrNonStandardScript)
	}

	if limit := DustThreshold(pkScript); value < limit {
		return fmt.Errorf("%w: %s output has %d sat, below %d", ErrDustOutput, class, value, limit)
	}

	return nil
}
