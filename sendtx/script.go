package sendtx

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/txscript/v2"
)

// maxDirectPush is the longest payload a direct push opcode (OP_DATA_1..OP_DATA_75) carries;
// a longer one up to MaxNoteSize takes OP_PUSHDATA1.
const maxDirectPush = 75

// ErrInvalidNoteScript is the root of every error of ExtractNotePayload and ParseNoteScript: the
// script is not exactly OP_RETURN followed by one minimal push.
var ErrInvalidNoteScript = errors.New("invalid SKY note script")

// NoteScript returns the output script that carries the note: OP_RETURN and one minimal push
// of the payload, a direct push for up to 75 bytes and OP_PUSHDATA1 for 76 to 80.
func NoteScript(n *Note) ([]byte, error) {
	payload, err := n.Encode()
	if err != nil {
		return nil, err
	}

	return payloadScript(payload), nil
}

// payloadScript wraps a payload of 1..MaxNoteSize bytes into OP_RETURN and its minimal push.
func payloadScript(payload []byte) []byte {
	script := make([]byte, 0, len(payload)+3)
	script = append(script, txscript.OP_RETURN)

	if len(payload) > maxDirectPush {
		script = append(script, txscript.OP_PUSHDATA1)
	}

	script = append(script, byte(len(payload))) //nolint:gosec // at most MaxNoteSize

	return append(script, payload...)
}

// ExtractNotePayload accepts exactly OP_RETURN followed by one minimal push of 1..MaxNoteSize
// bytes and returns the pushed bytes. It rejects a script without a push, with more than one
// push or with other opcodes, a truncated push, trailing bytes, and a push that is not the
// shortest encoding of its data (OP_PUSHDATA1 for 75 bytes or fewer, a direct push of a
// single byte that OP_1..OP_16 or OP_1NEGATE would encode, any wider PUSHDATA form).
func ExtractNotePayload(script []byte) ([]byte, error) {
	if len(script) < 2 || script[0] != txscript.OP_RETURN {
		return nil, fmt.Errorf("%w: not an OP_RETURN script", ErrInvalidNoteScript)
	}

	var (
		size   int
		header int // bytes of the push opcode and length
	)

	switch op := script[1]; {
	case op >= txscript.OP_DATA_1 && op <= txscript.OP_DATA_75:
		size, header = int(op), 1
	case op == txscript.OP_PUSHDATA1:
		if len(script) < 3 {
			return nil, fmt.Errorf("%w: truncated push", ErrInvalidNoteScript)
		}

		size, header = int(script[2]), 2
		if size <= maxDirectPush {
			return nil, fmt.Errorf("%w: non-minimal push (OP_PUSHDATA1 for %d bytes)", ErrInvalidNoteScript, size)
		}
	case op == txscript.OP_PUSHDATA2 || op == txscript.OP_PUSHDATA4:
		return nil, fmt.Errorf("%w: non-minimal or oversized push", ErrInvalidNoteScript)
	default:
		return nil, fmt.Errorf("%w: not a data push (opcode 0x%02x)", ErrInvalidNoteScript, op)
	}

	if size > MaxNoteSize {
		return nil, fmt.Errorf("%w: payload of %d bytes, more than %d", ErrInvalidNoteScript, size, MaxNoteSize)
	}

	body := script[1+header:]
	if len(body) < size {
		return nil, fmt.Errorf("%w: truncated push", ErrInvalidNoteScript)
	}

	if len(body) > size {
		return nil, fmt.Errorf("%w: more than one push or trailing bytes", ErrInvalidNoteScript)
	}

	if size == 1 && (body[0] >= 1 && body[0] <= 16 || body[0] == 0x81) {
		return nil, fmt.Errorf("%w: non-minimal push of a single byte", ErrInvalidNoteScript)
	}

	return body, nil
}

// ParseNoteScript decodes the note an output script carries; see ExtractNotePayload and
// DecodeNote for what is rejected.
func ParseNoteScript(script []byte) (*Note, error) {
	payload, err := ExtractNotePayload(script)
	if err != nil {
		return nil, err
	}

	return DecodeNote(payload)
}

// looksLikeNote reports whether an output script is an OP_RETURN whose first push starts with
// the SKY magic, however malformed the rest is. A deposit counts such outputs, so a malformed
// note is a rejected deposit rather than an ignored output.
func looksLikeNote(script []byte) bool {
	if len(script) < 2 || script[0] != txscript.OP_RETURN {
		return false
	}

	var data []byte

	switch op := script[1]; {
	case op >= txscript.OP_DATA_1 && op <= txscript.OP_DATA_75:
		data = script[2:]
	case op == txscript.OP_PUSHDATA1 && len(script) >= 3:
		data = script[3:]
	case op == txscript.OP_PUSHDATA2 && len(script) >= 4:
		data = script[4:]
	case op == txscript.OP_PUSHDATA4 && len(script) >= 6:
		data = script[6:]
	default:
		return false
	}

	return bytes.HasPrefix(data, Magic[:])
}
