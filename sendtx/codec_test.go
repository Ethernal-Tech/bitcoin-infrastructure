package sendtx_test

import (
	"bytes"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/sendtx"
)

func evmReceiver() sendtx.Receiver {
	return sendtx.Receiver{Encoding: sendtx.EncodingEVM, Bytes: bytes.Repeat([]byte{0xAB}, 20)}
}

func solanaReceiver() sendtx.Receiver {
	return sendtx.Receiver{Encoding: sendtx.EncodingSolana, Bytes: bytes.Repeat([]byte{0xCD}, 32)}
}

func cardanoReceiver(n int) sendtx.Receiver {
	return sendtx.Receiver{Encoding: sendtx.EncodingCardano, Bytes: bytes.Repeat([]byte{0xEF}, n)}
}

func TestNoteRoundTrip(t *testing.T) {
	t.Parallel()

	fees := []uint64{0, 1, 252, 253, 65_535, 65_536, 1_000_000, sendtx.MaxFee}
	receivers := map[string]sendtx.Receiver{
		"evm":            evmReceiver(),
		"solana":         solanaReceiver(),
		"cardano-1":      cardanoReceiver(1),
		"cardano-enterp": cardanoReceiver(29),
		"cardano-base":   cardanoReceiver(sendtx.MaxCardanoReceiverLen),
	}

	for name, rcv := range receivers {
		for _, typ := range []sendtx.NoteType{sendtx.TypeBridge, sendtx.TypeFund} {
			for _, bf := range fees {
				for _, of := range []uint64{0, 300, sendtx.MaxFee} {
					note := &sendtx.Note{Type: typ, DestChainID: 4, Receiver: rcv, BridgingFee: bf, OperationFee: of}

					payload, err := note.Encode()
					require.NoError(t, err, name)
					require.LessOrEqual(t, len(payload), sendtx.MaxNoteSize)

					got, err := sendtx.DecodeNote(payload)
					require.NoError(t, err, name)
					require.Equal(t, note, got)

					script, err := sendtx.NoteScript(note)
					require.NoError(t, err)

					fromScript, err := sendtx.ParseNoteScript(script)
					require.NoError(t, err)
					require.Equal(t, note, fromScript)
				}
			}
		}
	}
}

func TestNoteGoldenBytes(t *testing.T) {
	t.Parallel()

	// "SKY" 01 (v1) 01 (bridge) 04 (chain) 00 (EVM) 20 bytes, bridging fee 1000 (fd e8 03), op fee 5.
	note := &sendtx.Note{
		Type: sendtx.TypeBridge, DestChainID: 4, Receiver: evmReceiver(), BridgingFee: 1000, OperationFee: 5,
	}

	payload, err := note.Encode()
	require.NoError(t, err)
	require.Equal(t,
		"534b59"+"01"+"01"+"04"+"00"+hex.EncodeToString(evmReceiver().Bytes)+"fde803"+"05",
		hex.EncodeToString(payload))
	require.Len(t, payload, 3+1+1+1+1+20+3+1)

	script, err := sendtx.NoteScript(note)
	require.NoError(t, err)
	require.Equal(t, "6a"+"1f"+hex.EncodeToString(payload), hex.EncodeToString(script))
}

func TestNoteSizes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		rcv  sendtx.Receiver
		size int
	}{
		// 3 magic + 4 header + receiver + 2 fees of 1 byte
		{"evm", evmReceiver(), 7 + 20 + 2},
		{"solana", solanaReceiver(), 7 + 32 + 2},
		{"cardano-enterprise", cardanoReceiver(29), 7 + 1 + 29 + 2},
	}

	for _, tt := range tests {
		payload, err := (&sendtx.Note{Type: sendtx.TypeBridge, DestChainID: 1, Receiver: tt.rcv}).Encode()
		require.NoError(t, err, tt.name)
		require.Len(t, payload, tt.size, tt.name)
	}
}

// TestNoteMaxCardanoBase is the longest note possible: a 57-byte Cardano base address and both
// fees at the cap, 5 bytes each.
func TestNoteMaxCardanoBase(t *testing.T) {
	t.Parallel()

	note := &sendtx.Note{
		Type: sendtx.TypeBridge, DestChainID: 255, Receiver: cardanoReceiver(sendtx.MaxCardanoReceiverLen),
		BridgingFee: sendtx.MaxFee, OperationFee: sendtx.MaxFee,
	}

	payload, err := note.Encode()
	require.NoError(t, err)
	require.Len(t, payload, 3+1+1+1+1+1+57+5+5) // 75
	require.Len(t, payload, 75)
	require.LessOrEqual(t, len(payload), sendtx.MaxNoteSize)

	script, err := sendtx.NoteScript(note)
	require.NoError(t, err)
	require.Len(t, script, 77, "OP_RETURN, one direct push opcode, 75 bytes")
	require.EqualValues(t, 75, script[1])

	got, err := sendtx.ParseNoteScript(script)
	require.NoError(t, err)
	require.Equal(t, note, got)
}

// TestNoteWithUint64FeesWouldNotFit documents why the fees are capped: with fixed 8-byte fees the
// longest note is 81 bytes, and with a CompactSize of up to 9 bytes it is 83.
func TestNoteWithUint64FeesWouldNotFit(t *testing.T) {
	t.Parallel()

	require.Equal(t, 81, 3+1+1+1+1+1+sendtx.MaxCardanoReceiverLen+8+8)
	require.Equal(t, 83, 3+1+1+1+1+1+sendtx.MaxCardanoReceiverLen+9+9)
}

func validPayload(t *testing.T) []byte {
	t.Helper()

	payload, err := (&sendtx.Note{
		Type: sendtx.TypeBridge, DestChainID: 4, Receiver: evmReceiver(), BridgingFee: 1, OperationFee: 2,
	}).Encode()
	require.NoError(t, err)

	return payload
}

func TestDecodeNoteRejects(t *testing.T) {
	t.Parallel()

	valid := validPayload(t)

	with := func(edit func(p []byte)) []byte {
		p := bytes.Clone(valid)
		edit(p)

		return p
	}

	evm := hex.EncodeToString(evmReceiver().Bytes)
	build := func(prefixHex, feesHex string) []byte {
		b, err := hex.DecodeString(prefixHex + feesHex)
		require.NoError(t, err)

		return b
	}

	tests := map[string][]byte{
		"empty":               nil,
		"magic only":          []byte("SKY"),
		"header only":         valid[:7],
		"wrong magic":         with(func(p []byte) { p[0] = 'X' }),
		"wrong magic case":    with(func(p []byte) { p[1] = 'k' }),
		"version 0":           with(func(p []byte) { p[3] = 0 }),
		"version 2":           with(func(p []byte) { p[3] = 2 }),
		"type 0":              with(func(p []byte) { p[4] = 0 }),
		"type 3":              with(func(p []byte) { p[4] = 3 }),
		"encoding 3":          with(func(p []byte) { p[6] = 3 }),
		"encoding 255":        with(func(p []byte) { p[6] = 255 }),
		"trailing byte":       append(bytes.Clone(valid), 0x00),
		"trailing bytes":      append(bytes.Clone(valid), 1, 2, 3),
		"truncated receiver":  valid[:7+19],
		"missing fees":        valid[:7+20],
		"missing op fee":      valid[:len(valid)-1],
		"evm 19 bytes":        build("534b5901010400"+evm[:38], "0102"),
		"evm 21 bytes":        build("534b5901010400"+evm+"ff", "0102"),
		"solana 20 bytes":     build("534b5901010401"+evm, "0102"),
		"cardano no length":   build("534b59010104"+"02", ""),
		"cardano length 0":    build("534b59010104"+"02"+"00", "0102"),
		"cardano length 58":   build("534b59010104"+"02"+"3a"+hex.EncodeToString(bytes.Repeat([]byte{1}, 58)), "0102"),
		"cardano len too big": build("534b59010104"+"02"+"1d"+hex.EncodeToString(bytes.Repeat([]byte{1}, 28)), "0102"),
		"cardano len 255":     build("534b59010104"+"02"+"ff"+hex.EncodeToString(bytes.Repeat([]byte{1}, 40)), "0102"),
		// CompactSize must be the shortest form.
		"fee fd non-canonical":   build("534b5901010400"+evm, "fd0100"+"02"),
		"fee fd 252":             build("534b5901010400"+evm, "fdfc00"+"02"),
		"fee fe non-canonical":   build("534b5901010400"+evm, "fe01000000"+"02"),
		"fee fe 65535":           build("534b5901010400"+evm, "feffff0000"+"02"),
		"fee ff non-canonical":   build("534b5901010400"+evm, "ff0100000000000000"+"02"),
		"fee ff below 2^32":      build("534b5901010400"+evm, "ffffffffff00000000"+"02"),
		"op fee non-canonical":   build("534b5901010400"+evm, "01"+"fd0100"),
		"fee truncated varint":   build("534b5901010400"+evm, "fd01"),
		"fee truncated varint 2": build("534b5901010400"+evm, "01"+"fe0100"),
		// Canonical but above the cap of 2^32-1.
		"bridging fee above cap": build("534b5901010400"+evm, "ff0000000001000000"+"02"),
		"op fee above cap":       build("534b5901010400"+evm, "01"+"ff0000000001000000"),
		"both fees max u64":      build("534b5901010400"+evm, "ffffffffffffffffff"+"ffffffffffffffffff"),
		"over 80 bytes":          append(bytes.Clone(valid), bytes.Repeat([]byte{0}, 60)...),
	}

	for name, payload := range tests {
		got, err := sendtx.DecodeNote(payload)
		require.Error(t, err, name)
		require.ErrorIs(t, err, sendtx.ErrInvalidNote, name)
		require.Nil(t, got, name)
	}
}

func TestDecodeNoteAcceptsCapBoundary(t *testing.T) {
	t.Parallel()

	evm := hex.EncodeToString(evmReceiver().Bytes)
	payload, err := hex.DecodeString("534b5901010400" + evm + "feffffffff" + "fd0001")
	require.NoError(t, err)

	note, err := sendtx.DecodeNote(payload)
	require.NoError(t, err)
	require.EqualValues(t, sendtx.MaxFee, note.BridgingFee)
	require.EqualValues(t, 256, note.OperationFee)
	require.EqualValues(t, uint64(sendtx.MaxFee)+256, note.BridgingFee+note.OperationFee)
}

func TestEncodeRejects(t *testing.T) {
	t.Parallel()

	tests := map[string]*sendtx.Note{
		"type 0":         {Type: 0, Receiver: evmReceiver()},
		"type 3":         {Type: 3, Receiver: evmReceiver()},
		"encoding 3":     {Type: sendtx.TypeBridge, Receiver: sendtx.Receiver{Encoding: 3, Bytes: make([]byte, 20)}},
		"evm 19":         {Type: sendtx.TypeBridge, Receiver: sendtx.Receiver{Encoding: sendtx.EncodingEVM, Bytes: make([]byte, 19)}},
		"evm nil":        {Type: sendtx.TypeBridge, Receiver: sendtx.Receiver{Encoding: sendtx.EncodingEVM}},
		"solana 31":      {Type: sendtx.TypeBridge, Receiver: sendtx.Receiver{Encoding: sendtx.EncodingSolana, Bytes: make([]byte, 31)}},
		"cardano 0":      {Type: sendtx.TypeBridge, Receiver: cardanoReceiver(0)},
		"cardano 58":     {Type: sendtx.TypeBridge, Receiver: cardanoReceiver(58)},
		"bridging fee":   {Type: sendtx.TypeBridge, Receiver: evmReceiver(), BridgingFee: sendtx.MaxFee + 1},
		"operation fee":  {Type: sendtx.TypeBridge, Receiver: evmReceiver(), OperationFee: sendtx.MaxFee + 1},
		"fee max uint64": {Type: sendtx.TypeBridge, Receiver: evmReceiver(), BridgingFee: ^uint64(0)},
	}

	for name, note := range tests {
		payload, err := note.Encode()
		require.ErrorIs(t, err, sendtx.ErrInvalidNote, name)
		require.Nil(t, payload, name)

		_, err = sendtx.NoteScript(note)
		require.ErrorIs(t, err, sendtx.ErrInvalidNote, name)
	}
}

func TestNoteTypeString(t *testing.T) {
	t.Parallel()

	require.Equal(t, "bridge", sendtx.TypeBridge.String())
	require.Equal(t, "fund", sendtx.TypeFund.String())
	require.Equal(t, "unknown(9)", sendtx.NoteType(9).String())
}

func FuzzDecodeNote(f *testing.F) {
	for _, n := range []*sendtx.Note{
		{Type: sendtx.TypeBridge, DestChainID: 4, Receiver: evmReceiver(), BridgingFee: 1000, OperationFee: 5},
		{Type: sendtx.TypeFund, DestChainID: 12, Receiver: solanaReceiver()},
		{
			Type: sendtx.TypeBridge, DestChainID: 255, Receiver: cardanoReceiver(sendtx.MaxCardanoReceiverLen),
			BridgingFee: sendtx.MaxFee, OperationFee: sendtx.MaxFee,
		},
	} {
		payload, err := n.Encode()
		require.NoError(f, err)
		f.Add(payload)
	}

	f.Add([]byte("SKY"))
	f.Add([]byte{})
	f.Add([]byte("SKY\x01\x01\x04\x02\x00\xfd\x00\x00"))
	f.Add([]byte("SKY\x01\x01\x04\x00" + string(bytes.Repeat([]byte{1}, 20)) + "\xff\xff\xff\xff\xff\xff\xff\xff\xff\x01"))

	f.Fuzz(func(t *testing.T, data []byte) {
		note, err := sendtx.DecodeNote(data)
		if err != nil {
			require.ErrorIs(t, err, sendtx.ErrInvalidNote)
			require.Nil(t, note)

			return
		}

		// Whatever the decoder accepts is canonical and valid: it encodes back to the same bytes.
		require.NoError(t, note.Validate())
		require.LessOrEqual(t, len(data), sendtx.MaxNoteSize)

		again, err := note.Encode()
		require.NoError(t, err)
		require.Equal(t, data, again)
	})
}
