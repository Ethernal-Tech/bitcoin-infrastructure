package sendtx_test

import (
	"testing"

	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/sendtx"
)

type depositFixture struct {
	bridge      []byte
	userScript  []byte
	note        *sendtx.Note
	noteScript  []byte
	bridgeValue int64
}

func newDepositFixture(t *testing.T) depositFixture {
	t.Helper()

	_, bridge := testAddr(t, "p2tr", "bridge")
	_, user := testAddr(t, "p2wpkh", "user")
	note := &sendtx.Note{
		Type: sendtx.TypeBridge, DestChainID: 4, Receiver: cardanoReceiver(57), BridgingFee: 1_000, OperationFee: 300,
	}

	noteScript, err := sendtx.NoteScript(note)
	require.NoError(t, err)

	return depositFixture{bridge: bridge, userScript: user, note: note, noteScript: noteScript, bridgeValue: 50_000}
}

func (f depositFixture) tx(outs ...*wire.TxOut) *wire.MsgTx {
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: 1}, nil, nil))
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: 2}, nil, nil))

	for _, o := range outs {
		tx.AddTxOut(o)
	}

	return tx
}

func (f depositFixture) valid() *wire.MsgTx {
	return f.tx(
		wire.NewTxOut(f.bridgeValue, f.bridge),
		wire.NewTxOut(0, f.noteScript),
		wire.NewTxOut(7_000, f.userScript),
	)
}

func TestParseDepositValid(t *testing.T) {
	t.Parallel()

	f := newDepositFixture(t)

	d, err := sendtx.ParseDeposit(f.valid(), [][]byte{f.bridge}, f.userScript)
	require.NoError(t, err)
	require.Equal(t, f.note, d.Note)
	require.Equal(t, 0, d.BridgeOutput)
	require.Equal(t, 1, d.NoteOutput)
	require.EqualValues(t, 50_000, d.Value)
	require.EqualValues(t, 50_000-1_000-300, d.BridgedAmount)
	require.Equal(t, f.userScript, d.RefundScript)
}

func TestParseDepositOutputOrderDoesNotMatter(t *testing.T) {
	t.Parallel()

	f := newDepositFixture(t)
	tx := f.tx(
		wire.NewTxOut(7_000, f.userScript),
		wire.NewTxOut(0, f.noteScript),
		wire.NewTxOut(f.bridgeValue, f.bridge),
	)

	d, err := sendtx.ParseDeposit(tx, [][]byte{f.bridge}, nil)
	require.NoError(t, err)
	require.Equal(t, 2, d.BridgeOutput)
	require.Equal(t, 1, d.NoteOutput)
	require.Nil(t, d.RefundScript, "no prevout given")
}

func TestParseDepositFundType(t *testing.T) {
	t.Parallel()

	f := newDepositFixture(t)
	fund := &sendtx.Note{Type: sendtx.TypeFund, DestChainID: 4, Receiver: evmReceiver()}

	script, err := sendtx.NoteScript(fund)
	require.NoError(t, err)

	d, err := sendtx.ParseDeposit(f.tx(wire.NewTxOut(9_000, f.bridge), wire.NewTxOut(0, script)),
		[][]byte{f.bridge}, f.userScript)
	require.NoError(t, err)
	require.Equal(t, sendtx.TypeFund, d.Note.Type)
	require.EqualValues(t, 9_000, d.BridgedAmount)
}

func TestParseDepositRejects(t *testing.T) {
	t.Parallel()

	f := newDepositFixture(t)
	_, other := testAddr(t, "p2tr", "somebody-else")
	bridges := [][]byte{f.bridge}

	nonMinimalNote := func() []byte {
		payload, err := f.note.Encode()
		require.NoError(t, err)

		return append([]byte{txscript.OP_RETURN, txscript.OP_PUSHDATA1, byte(len(payload))}, payload...)
	}

	tests := map[string]struct {
		tx   *wire.MsgTx
		want error
	}{
		"no inputs": {
			wire.NewMsgTx(2), sendtx.ErrInvalidDeposit,
		},
		"no bridge output": {
			f.tx(wire.NewTxOut(f.bridgeValue, other), wire.NewTxOut(0, f.noteScript)), sendtx.ErrNoBridgeOutput,
		},
		"two bridge outputs": {
			f.tx(wire.NewTxOut(f.bridgeValue, f.bridge), wire.NewTxOut(10_000, f.bridge), wire.NewTxOut(0, f.noteScript)),
			sendtx.ErrMultipleBridgeOutputs,
		},
		"no note": {
			f.tx(wire.NewTxOut(f.bridgeValue, f.bridge), wire.NewTxOut(5_000, f.userScript)), sendtx.ErrNoNote,
		},
		"foreign OP_RETURN is not a note": {
			f.tx(wire.NewTxOut(f.bridgeValue, f.bridge), wire.NewTxOut(0, []byte{txscript.OP_RETURN, 2, 'h', 'i'})),
			sendtx.ErrNoNote,
		},
		"two notes": {
			f.tx(wire.NewTxOut(f.bridgeValue, f.bridge), wire.NewTxOut(0, f.noteScript), wire.NewTxOut(0, f.noteScript)),
			sendtx.ErrMultipleNotes,
		},
		"two different notes": {
			f.tx(wire.NewTxOut(f.bridgeValue, f.bridge), wire.NewTxOut(0, f.noteScript),
				wire.NewTxOut(0, append([]byte{txscript.OP_RETURN, 4}, "SKYB"...))),
			sendtx.ErrMultipleNotes,
		},
		"non-minimal note push": {
			f.tx(wire.NewTxOut(f.bridgeValue, f.bridge), wire.NewTxOut(0, nonMinimalNote())), sendtx.ErrInvalidNoteScript,
		},
		"note behind PUSHDATA2": {
			f.tx(wire.NewTxOut(f.bridgeValue, f.bridge),
				wire.NewTxOut(0, append([]byte{txscript.OP_RETURN, txscript.OP_PUSHDATA2, 3, 0}, "SKY"...))),
			sendtx.ErrInvalidNoteScript,
		},
		"note behind PUSHDATA4": {
			f.tx(wire.NewTxOut(f.bridgeValue, f.bridge),
				wire.NewTxOut(0, append([]byte{txscript.OP_RETURN, txscript.OP_PUSHDATA4, 3, 0, 0, 0}, "SKY"...))),
			sendtx.ErrInvalidNoteScript,
		},
		"note with a second push": {
			f.tx(wire.NewTxOut(f.bridgeValue, f.bridge), wire.NewTxOut(0, append(f.noteScript[:len(f.noteScript):len(f.noteScript)], 1, 2))),
			sendtx.ErrInvalidNoteScript,
		},
		"note of another version": {
			f.tx(wire.NewTxOut(f.bridgeValue, f.bridge),
				wire.NewTxOut(0, append([]byte{txscript.OP_RETURN, 8}, "SKY\x02\x01\x04\x00\x00"...))),
			sendtx.ErrInvalidNote,
		},
		"fees above value": {
			f.tx(wire.NewTxOut(1_299, f.bridge), wire.NewTxOut(0, f.noteScript)), sendtx.ErrFeesExceedValue,
		},
		"zero value with fees": {
			f.tx(wire.NewTxOut(0, f.bridge), wire.NewTxOut(0, f.noteScript)), sendtx.ErrFeesExceedValue,
		},
	}

	for name, tt := range tests {
		d, err := sendtx.ParseDeposit(tt.tx, bridges, f.userScript)
		require.ErrorIs(t, err, tt.want, name)
		require.Nil(t, d, name)
	}

	// Every rejection of a deposit wraps ErrInvalidDeposit, except those of the note itself,
	// which wrap both.
	_, err := sendtx.ParseDeposit(tests["non-minimal note push"].tx, bridges, nil)
	require.ErrorIs(t, err, sendtx.ErrInvalidDeposit)
	require.ErrorIs(t, err, sendtx.ErrInvalidNoteScript)

	_, err = sendtx.ParseDeposit(nil, bridges, nil)
	require.ErrorIs(t, err, sendtx.ErrInvalidDeposit)

	_, err = sendtx.ParseDeposit(f.valid(), nil, nil)
	require.ErrorIs(t, err, sendtx.ErrNoBridgeOutput, "no bridge address configured")

	_, err = sendtx.ParseDeposit(f.valid(), [][]byte{nil, {}}, nil)
	require.ErrorIs(t, err, sendtx.ErrNoBridgeOutput, "empty bridge scripts match nothing")
}

func TestParseDepositFeesEqualValue(t *testing.T) {
	t.Parallel()

	f := newDepositFixture(t)

	d, err := sendtx.ParseDeposit(f.tx(wire.NewTxOut(1_300, f.bridge), wire.NewTxOut(0, f.noteScript)),
		[][]byte{f.bridge}, nil)
	require.NoError(t, err)
	require.Zero(t, d.BridgedAmount)
}

func TestParseDepositMaxFeesDoNotOverflow(t *testing.T) {
	t.Parallel()

	f := newDepositFixture(t)
	note := &sendtx.Note{
		Type: sendtx.TypeBridge, DestChainID: 4, Receiver: evmReceiver(),
		BridgingFee: sendtx.MaxFee, OperationFee: sendtx.MaxFee,
	}

	script, err := sendtx.NoteScript(note)
	require.NoError(t, err)

	tx := f.tx(wire.NewTxOut(2*sendtx.MaxFee, f.bridge), wire.NewTxOut(0, script))
	d, err := sendtx.ParseDeposit(tx, [][]byte{f.bridge}, nil)
	require.NoError(t, err)
	require.Zero(t, d.BridgedAmount)

	tx = f.tx(wire.NewTxOut(2*sendtx.MaxFee-1, f.bridge), wire.NewTxOut(0, script))
	_, err = sendtx.ParseDeposit(tx, [][]byte{f.bridge}, nil)
	require.ErrorIs(t, err, sendtx.ErrFeesExceedValue)

	tx = f.tx(wire.NewTxOut(-1, f.bridge), wire.NewTxOut(0, script))
	_, err = sendtx.ParseDeposit(tx, [][]byte{f.bridge}, nil)
	require.ErrorIs(t, err, sendtx.ErrFeesExceedValue, "negative value")
}

// TestParseDepositPreviousBridgeAddress covers the VSU period, when deposits to the previous
// bridge address are still valid.
func TestParseDepositPreviousBridgeAddress(t *testing.T) {
	t.Parallel()

	f := newDepositFixture(t)
	_, previous := testAddr(t, "p2tr", "previous-bridge")
	bridges := [][]byte{f.bridge, previous}

	_, err := sendtx.ParseDeposit(
		f.tx(wire.NewTxOut(f.bridgeValue, previous), wire.NewTxOut(0, f.noteScript)), bridges, nil)
	require.NoError(t, err)

	// One output to each address is two outputs to the bridge.
	_, err = sendtx.ParseDeposit(
		f.tx(wire.NewTxOut(f.bridgeValue, previous), wire.NewTxOut(f.bridgeValue, f.bridge),
			wire.NewTxOut(0, f.noteScript)), bridges, nil)
	require.ErrorIs(t, err, sendtx.ErrMultipleBridgeOutputs)
}

func TestRefundScriptOnlyForStandardClasses(t *testing.T) {
	t.Parallel()

	f := newDepositFixture(t)

	for _, kind := range []string{"p2pkh", "p2sh", "p2wpkh", "p2wsh", "p2tr"} {
		_, script := testAddr(t, kind, "refund")
		require.True(t, sendtx.IsStandardRefundScript(script), kind)

		d, err := sendtx.ParseDeposit(f.valid(), [][]byte{f.bridge}, script)
		require.NoError(t, err)
		require.Equal(t, script, d.RefundScript, kind)
	}

	pubKey := append(append([]byte{33}, make([]byte, 33)...), txscript.OP_CHECKSIG)
	nonStandard := map[string][]byte{
		"nil":               nil,
		"empty":             {},
		"bare pubkey":       pubKey,
		"op_return":         f.noteScript,
		"anchor":            {txscript.OP_1, 2, 0x4e, 0x73},
		"unknown witness":   append([]byte{txscript.OP_2, 32}, make([]byte, 32)...),
		"bare OP_TRUE":      {txscript.OP_TRUE},
		"almost p2wpkh":     append([]byte{txscript.OP_0, 19}, make([]byte, 19)...),
		"p2tr plus a byte":  append(append([]byte{txscript.OP_1, 32}, make([]byte, 32)...), txscript.OP_NOP),
		"bare 1-of-1 multi": append(append([]byte{txscript.OP_1, 33}, make([]byte, 33)...), txscript.OP_1, txscript.OP_CHECKMULTISIG),
	}

	for name, script := range nonStandard {
		require.False(t, sendtx.IsStandardRefundScript(script), name)

		d, err := sendtx.ParseDeposit(f.valid(), [][]byte{f.bridge}, script)
		require.NoError(t, err, name)
		require.Nil(t, d.RefundScript, name)
	}
}

func TestParseDepositRefundScriptIsCopied(t *testing.T) {
	t.Parallel()

	f := newDepositFixture(t)
	prevout := append([]byte(nil), f.userScript...)

	d, err := sendtx.ParseDeposit(f.valid(), [][]byte{f.bridge}, prevout)
	require.NoError(t, err)

	prevout[2] ^= 0xff

	require.Equal(t, f.userScript, d.RefundScript)
}
