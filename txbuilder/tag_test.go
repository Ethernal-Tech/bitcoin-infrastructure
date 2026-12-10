package txbuilder_test

import (
	"encoding/hex"
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
)

func TestTagScripts(t *testing.T) {
	t.Parallel()

	// OP_RETURN, a 12-byte push, "SKYB", batch id 1 as little-endian uint64
	require.Equal(t, "6a0c534b59420100000000000000", hex.EncodeToString(txbuilder.BatchTagScript(1)))
	require.Equal(t, "6a0c534b59430100000000000000", hex.EncodeToString(txbuilder.CancelTagScript(1)))
	require.Equal(t, "6a0c534b5942efcdab8967452301", hex.EncodeToString(txbuilder.BatchTagScript(0x0123456789abcdef)))

	for _, id := range []uint64{0, 1, 255, 256, math.MaxUint32, math.MaxUint64} {
		got, ok := txbuilder.ParseBatchTag(txbuilder.BatchTagScript(id))
		require.True(t, ok)
		require.Equal(t, id, got)

		got, ok = txbuilder.ParseCancelTag(txbuilder.CancelTagScript(id))
		require.True(t, ok)
		require.Equal(t, id, got)

		// a batch tag is not a cancel tag and the other way round
		_, ok = txbuilder.ParseCancelTag(txbuilder.BatchTagScript(id))
		require.False(t, ok)

		_, ok = txbuilder.ParseBatchTag(txbuilder.CancelTagScript(id))
		require.False(t, ok)
	}
}

func TestParseTagRejectsOtherScripts(t *testing.T) {
	t.Parallel()

	good := txbuilder.BatchTagScript(9)

	for name, script := range map[string][]byte{
		"empty":           nil,
		"truncated":       good[:len(good)-1],
		"trailing byte":   append(append([]byte(nil), good...), 0),
		"no OP_RETURN":    append([]byte{0x51}, good[1:]...),
		"wrong length":    append([]byte{0x6a, 0x0b}, good[2:len(good)-1]...),
		"PUSHDATA1 push":  append([]byte{0x6a, 0x4c, 0x0c}, good[2:]...),
		"another magic":   append([]byte{0x6a, 0x0c, 'S', 'K', 'Y', 'X'}, good[6:]...),
		"lower case SKYb": append([]byte{0x6a, 0x0c, 'S', 'K', 'Y', 'b'}, good[6:]...),
	} {
		_, ok := txbuilder.ParseBatchTag(script)
		require.False(t, ok, name)
	}
}

func TestAnchorScript(t *testing.T) {
	t.Parallel()

	require.Equal(t, "51024e73", hex.EncodeToString(txbuilder.AnchorScript()))
	require.True(t, txbuilder.IsAnchorScript(txbuilder.AnchorScript()))
	require.False(t, txbuilder.IsAnchorScript(p2tr(1)))
	require.False(t, txbuilder.IsAnchorScript(nil))

	// the returned slice is a copy
	script := txbuilder.AnchorScript()
	script[3] = 0

	require.Equal(t, "51024e73", hex.EncodeToString(txbuilder.AnchorScript()))
}
