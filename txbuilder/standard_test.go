package txbuilder_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
)

func futureWitness(version byte, program int) []byte {
	return append([]byte{0x50 + version, byte(program)}, bytes.Repeat([]byte{7}, program)...)
}

func TestClassifyScript(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		script []byte
		want   txbuilder.ScriptClass
	}{
		{"P2PKH", p2pkh(1), txbuilder.ClassP2PKH},
		{"P2SH", p2sh(1), txbuilder.ClassP2SH},
		{"P2WPKH", p2wpkh(1), txbuilder.ClassP2WPKH},
		{"P2WSH", p2wsh(1), txbuilder.ClassP2WSH},
		{"P2TR", p2tr(1), txbuilder.ClassP2TR},
		{"witness v1, 2 bytes (the anchor)", futureWitness(1, 2), txbuilder.ClassWitnessUnknown},
		{"witness v1, 31 bytes", futureWitness(1, 31), txbuilder.ClassWitnessUnknown},
		{"witness v1, 40 bytes", futureWitness(1, 40), txbuilder.ClassWitnessUnknown},
		{"witness v2", futureWitness(2, 32), txbuilder.ClassWitnessUnknown},
		{"witness v16", futureWitness(16, 20), txbuilder.ClassWitnessUnknown},
		{"witness v1, 41 bytes", futureWitness(1, 41), txbuilder.ClassNonStandard},
		{"witness v1, 1 byte", futureWitness(1, 1), txbuilder.ClassNonStandard},
		{"witness v0, 21 bytes", append([]byte{0x00, 21}, bytes.Repeat([]byte{7}, 21)...), txbuilder.ClassNonStandard},
		{"push length does not match", append(futureWitness(2, 20), 0), txbuilder.ClassNonStandard},
		{"opcode after version is not a push", []byte{0x52, 0x51, 0x51}, txbuilder.ClassNonStandard},
		{"empty", nil, txbuilder.ClassNonStandard},
		{"OP_RETURN", []byte{0x6a, 0x01, 0x01}, txbuilder.ClassNonStandard},
		{"P2PK", append(append([]byte{33}, bytes.Repeat([]byte{2}, 33)...), 0xac), txbuilder.ClassNonStandard},
		{"P2PKH with a trailing byte", append(p2pkh(1), 0x00), txbuilder.ClassNonStandard},
	} {
		require.Equal(t, tc.want, txbuilder.ClassifyScript(tc.script), tc.name)
	}
}

func TestScriptClassString(t *testing.T) {
	t.Parallel()

	require.Equal(t, "P2PKH", txbuilder.ClassP2PKH.String())
	require.Equal(t, "P2SH", txbuilder.ClassP2SH.String())
	require.Equal(t, "P2WPKH", txbuilder.ClassP2WPKH.String())
	require.Equal(t, "P2WSH", txbuilder.ClassP2WSH.String())
	require.Equal(t, "P2TR", txbuilder.ClassP2TR.String())
	require.Equal(t, "witness-unknown", txbuilder.ClassWitnessUnknown.String())
	require.Equal(t, "non-standard", txbuilder.ClassNonStandard.String())
}

// TestValidateOutputDustLimits: each class is accepted at its limit and refused one satoshi
// below it.
func TestValidateOutputDustLimits(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		script []byte
		limit  int64
	}{
		{"P2PKH", p2pkh(1), 546},
		{"P2SH", p2sh(1), 540},
		{"P2WPKH", p2wpkh(1), 294},
		{"P2WSH", p2wsh(1), 330},
		{"P2TR", p2tr(1), 330},
		{"witness v1, 2 bytes", futureWitness(1, 2), 240},
		{"witness v2, 20 bytes", futureWitness(2, 20), 3 * (8 + 1 + 22 + 67)},
		{"witness v3, 40 bytes", futureWitness(3, 40), 3 * (8 + 1 + 42 + 67)},
	} {
		require.NoError(t, txbuilder.ValidateOutput(tc.script, tc.limit), tc.name)
		require.NoError(t, txbuilder.ValidateOutput(tc.script, tc.limit+1_000_000), tc.name)
		require.Equal(t, tc.limit, txbuilder.DustThreshold(tc.script), tc.name)

		err := txbuilder.ValidateOutput(tc.script, tc.limit-1)
		require.ErrorIs(t, err, txbuilder.ErrDustOutput, tc.name)
		require.NotErrorIs(t, err, txbuilder.ErrNonStandardScript, tc.name)

		require.ErrorIs(t, txbuilder.ValidateOutput(tc.script, 0), txbuilder.ErrDustOutput, tc.name)
	}
}

func TestValidateOutputRefusesEveryNonStandardClass(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		script []byte
	}{
		{"P2PK compressed", append(append([]byte{33}, bytes.Repeat([]byte{2}, 33)...), 0xac)},
		{"P2PK uncompressed", append(append([]byte{65}, bytes.Repeat([]byte{4}, 65)...), 0xac)},
		{"bare 1-of-1 multisig", append(append([]byte{0x51, 33}, bytes.Repeat([]byte{2}, 33)...), 0x51, 0xae)},
		{"OP_RETURN data carrier", []byte{0x6a, 0x04, 1, 2, 3, 4}},
		{"OP_TRUE", []byte{0x51}},
		{"witness v0 of an unknown size", append([]byte{0x00, 0x10}, bytes.Repeat([]byte{7}, 16)...)},
		{"witness program above 40 bytes", futureWitness(5, 41)},
		{"empty script", nil},
		{"garbage", []byte{0xff, 0xfe, 0x00}},
	} {
		// a huge value does not make a non-standard script standard
		err := txbuilder.ValidateOutput(tc.script, 1_000_000_000)
		require.ErrorIs(t, err, txbuilder.ErrNonStandardScript, tc.name)
		require.NotErrorIs(t, err, txbuilder.ErrDustOutput, tc.name)
	}
}

func TestValidateOutputAcceptsEveryStandardClass(t *testing.T) {
	t.Parallel()

	for _, script := range [][]byte{p2pkh(1), p2sh(1), p2wpkh(1), p2wsh(1), p2tr(1), futureWitness(2, 32), futureWitness(16, 40)} {
		require.NoError(t, txbuilder.ValidateOutput(script, 100_000))
	}
}
