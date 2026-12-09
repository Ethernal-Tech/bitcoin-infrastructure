package sendtx_test

import (
	"bytes"
	"encoding/hex"
	"testing"

	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/sendtx"
)

// rawScript builds OP_RETURN followed by the given script bytes.
func rawScript(tail ...byte) []byte {
	return append([]byte{txscript.OP_RETURN}, tail...)
}

func pushed(op []byte, n int) []byte {
	return append(bytes.Clone(op), bytes.Repeat([]byte{0x5A}, n)...)
}

// TestExtractNotePayloadPushBoundary checks that 75 bytes take a direct push and 76 to 80 take
// OP_PUSHDATA1, and that the other form of each is refused.
func TestExtractNotePayloadPushBoundary(t *testing.T) {
	t.Parallel()

	for size := 2; size <= sendtx.MaxNoteSize; size++ {
		payload := bytes.Repeat([]byte{0x5A}, size)

		var script []byte
		if size <= 75 {
			script = pushed(rawScript(byte(size)), size)
		} else {
			script = pushed(rawScript(txscript.OP_PUSHDATA1, byte(size)), size)
		}

		got, err := sendtx.ExtractNotePayload(script)
		require.NoError(t, err, "size %d", size)
		require.Equal(t, payload, got)

		// The builder produces the same bytes the strict parser accepts.
		require.Equal(t, script, minimalScript(payload), "size %d", size)

		// The other encoding of the same data is not minimal.
		var other []byte
		if size <= 75 {
			other = pushed(rawScript(txscript.OP_PUSHDATA1, byte(size)), size)
		} else {
			other = pushed(rawScript(byte(size)), size) // opcodes 76 to 78 are PUSHDATA1/2/4
		}

		_, err = sendtx.ExtractNotePayload(other)
		require.Error(t, err, "size %d other form", size)
	}
}

// minimalScript wraps a payload of 2..80 bytes in OP_RETURN and its minimal push, written out
// independently of the code under test.
func minimalScript(payload []byte) []byte {
	if len(payload) <= 75 {
		return append([]byte{txscript.OP_RETURN, byte(len(payload))}, payload...)
	}

	return append([]byte{txscript.OP_RETURN, txscript.OP_PUSHDATA1, byte(len(payload))}, payload...)
}

func TestExtractNotePayload75And76Bytes(t *testing.T) {
	t.Parallel()

	got, err := sendtx.ExtractNotePayload(pushed(rawScript(75), 75))
	require.NoError(t, err)
	require.Len(t, got, 75)

	// 76 bytes need OP_PUSHDATA1: a direct push opcode of 76 is OP_PUSHDATA1 itself.
	got, err = sendtx.ExtractNotePayload(pushed(rawScript(txscript.OP_PUSHDATA1, 76), 76))
	require.NoError(t, err)
	require.Len(t, got, 76)

	// OP_PUSHDATA1 for 75 bytes is not minimal.
	_, err = sendtx.ExtractNotePayload(pushed(rawScript(txscript.OP_PUSHDATA1, 75), 75))
	require.ErrorIs(t, err, sendtx.ErrInvalidNoteScript)
	require.ErrorContains(t, err, "non-minimal")

	// 81 bytes are over the limit.
	_, err = sendtx.ExtractNotePayload(pushed(rawScript(txscript.OP_PUSHDATA1, 81), 81))
	require.ErrorIs(t, err, sendtx.ErrInvalidNoteScript)
}

func TestExtractNotePayloadRejects(t *testing.T) {
	t.Parallel()

	data := []byte("SKYxxxxx")
	push := func(d []byte) []byte { return append([]byte{byte(len(d))}, d...) }

	tests := map[string][]byte{
		"empty":                 nil,
		"OP_RETURN only":        {txscript.OP_RETURN},
		"not OP_RETURN":         append([]byte{txscript.OP_1}, push(data)...),
		"OP_RETURN OP_0":        rawScript(txscript.OP_0),
		"OP_RETURN OP_1":        rawScript(txscript.OP_1),
		"OP_RETURN OP_16":       rawScript(txscript.OP_16),
		"OP_RETURN OP_1NEGATE":  rawScript(txscript.OP_1NEGATE),
		"opcode instead":        rawScript(txscript.OP_DUP, txscript.OP_DUP),
		"two pushes":            append(rawScript(push(data)...), push(data)...),
		"two pushes one empty":  append(rawScript(push(data)...), txscript.OP_0),
		"push then opcode":      append(rawScript(push(data)...), txscript.OP_NOP),
		"trailing byte":         append(rawScript(push(data)...), 0x00),
		"push truncated":        rawScript(8, 'S', 'K', 'Y'),
		"pushdata1 no length":   rawScript(txscript.OP_PUSHDATA1),
		"pushdata1 truncated":   rawScript(txscript.OP_PUSHDATA1, 76, 1, 2, 3),
		"pushdata1 for 8 bytes": append(rawScript(txscript.OP_PUSHDATA1, 8), data...),
		"pushdata1 for 0":       rawScript(txscript.OP_PUSHDATA1, 0),
		"pushdata2 for 8 bytes": append(rawScript(txscript.OP_PUSHDATA2, 8, 0), data...),
		"pushdata2 for 76":      pushed(rawScript(txscript.OP_PUSHDATA2, 76, 0), 76),
		"pushdata4 for 8 bytes": append(rawScript(txscript.OP_PUSHDATA4, 8, 0, 0, 0), data...),
		"single byte 0x01":      rawScript(1, 0x01),
		"single byte 0x10":      rawScript(1, 0x10),
		"single byte 0x81":      rawScript(1, 0x81),
		"payload of 81":         pushed(rawScript(txscript.OP_PUSHDATA1, 81), 81),
		"payload of 200":        pushed(rawScript(txscript.OP_PUSHDATA1, 200), 200),
	}

	for name, script := range tests {
		got, err := sendtx.ExtractNotePayload(script)
		require.Error(t, err, name)
		require.ErrorIs(t, err, sendtx.ErrInvalidNoteScript, name)
		require.Nil(t, got, name)
	}

	// A single byte that no OP_N form covers is a minimal direct push.
	got, err := sendtx.ExtractNotePayload(rawScript(1, 0x11))
	require.NoError(t, err)
	require.Equal(t, []byte{0x11}, got)
}

func TestParseNoteScriptRejectsMultiPush(t *testing.T) {
	t.Parallel()

	note := &sendtx.Note{Type: sendtx.TypeBridge, DestChainID: 4, Receiver: evmReceiver(), BridgingFee: 1}

	script, err := sendtx.NoteScript(note)
	require.NoError(t, err)

	// A second push after a valid note.
	_, err = sendtx.ParseNoteScript(append(bytes.Clone(script), 0x01, 0x42))
	require.ErrorIs(t, err, sendtx.ErrInvalidNoteScript)

	// The same note split into two pushes.
	payload, err := note.Encode()
	require.NoError(t, err)

	split := rawScript(byte(10))
	split = append(split, payload[:10]...)
	split = append(split, byte(len(payload)-10))
	split = append(split, payload[10:]...)

	_, err = sendtx.ParseNoteScript(split)
	require.ErrorIs(t, err, sendtx.ErrInvalidNoteScript)

	// The same note behind a non-minimal OP_PUSHDATA1.
	nonMinimal := append(rawScript(txscript.OP_PUSHDATA1, byte(len(payload))), payload...)
	_, err = sendtx.ParseNoteScript(nonMinimal)
	require.ErrorIs(t, err, sendtx.ErrInvalidNoteScript)

	// A valid push whose content is not a note is a note error, not a script error.
	_, err = sendtx.ParseNoteScript(rawScript(4, 'S', 'K', 'Y', 'B'))
	require.ErrorIs(t, err, sendtx.ErrInvalidNote)
}

func TestNoteScriptMatchesScriptBuilder(t *testing.T) {
	t.Parallel()

	for _, rcv := range []sendtx.Receiver{evmReceiver(), solanaReceiver(), cardanoReceiver(57)} {
		note := &sendtx.Note{Type: sendtx.TypeFund, DestChainID: 9, Receiver: rcv, BridgingFee: 70_000}

		payload, err := note.Encode()
		require.NoError(t, err)

		want, err := txscript.NewScriptBuilder().AddOp(txscript.OP_RETURN).AddData(payload).Script()
		require.NoError(t, err)

		got, err := sendtx.NoteScript(note)
		require.NoError(t, err)
		require.Equal(t, hex.EncodeToString(want), hex.EncodeToString(got))
	}
}

func FuzzParseNoteScript(f *testing.F) {
	for _, n := range []*sendtx.Note{
		{Type: sendtx.TypeBridge, DestChainID: 4, Receiver: evmReceiver(), BridgingFee: 1000, OperationFee: 5},
		{
			Type: sendtx.TypeBridge, DestChainID: 255, Receiver: cardanoReceiver(sendtx.MaxCardanoReceiverLen),
			BridgingFee: sendtx.MaxFee, OperationFee: sendtx.MaxFee,
		},
	} {
		script, err := sendtx.NoteScript(n)
		require.NoError(f, err)
		f.Add(script)
	}

	f.Add([]byte{txscript.OP_RETURN})
	f.Add(pushed(rawScript(txscript.OP_PUSHDATA1, 76), 76))
	f.Add(pushed(rawScript(75), 75))

	f.Fuzz(func(t *testing.T, script []byte) {
		payload, err := sendtx.ExtractNotePayload(script)
		if err != nil {
			require.ErrorIs(t, err, sendtx.ErrInvalidNoteScript)

			return
		}

		// An accepted script is exactly OP_RETURN and the minimal push of the payload.
		require.NotEmpty(t, payload)
		require.LessOrEqual(t, len(payload), sendtx.MaxNoteSize)
		require.Equal(t, minimalScript(payload), script)

		note, err := sendtx.ParseNoteScript(script)
		if err != nil {
			return
		}

		// Whatever parses as a note is counted as one by ParseDeposit.
		require.True(t, sendtx.IsNoteCandidate(script))

		again, err := sendtx.NoteScript(note)
		require.NoError(t, err)
		require.Equal(t, script, again)
	})
}
