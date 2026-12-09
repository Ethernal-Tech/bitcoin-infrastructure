package sendtx_test

import (
	"bytes"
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

func newDepositFixtureTB(tb testing.TB) depositFixture {
	tb.Helper()

	t, ok := tb.(*testing.T)
	if ok {
		return newDepositFixture(t)
	}

	// A fuzz target's seed corpus is set up with *testing.F: build the same fixture by hand.
	note := &sendtx.Note{
		Type: sendtx.TypeBridge, DestChainID: 4, Receiver: cardanoReceiver(57), BridgingFee: 1_000, OperationFee: 300,
	}

	noteScript, err := sendtx.NoteScript(note)
	require.NoError(tb, err)

	return depositFixture{
		bridge:     append([]byte{txscript.OP_1, 32}, seed("bridge")...),
		userScript: append([]byte{txscript.OP_0, 20}, seed("user")[:20]...),
		note:       note, noteScript: noteScript, bridgeValue: 50_000,
	}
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

// TestParseDepositNothingToBridge: fees that are not less than V leave nothing to bridge, for
// bridge and fund notes alike.
func TestParseDepositNothingToBridge(t *testing.T) {
	t.Parallel()

	f := newDepositFixture(t)
	fund := &sendtx.Note{Type: sendtx.TypeFund, DestChainID: 4, Receiver: evmReceiver(), BridgingFee: 1_000, OperationFee: 300}

	fundScript, err := sendtx.NoteScript(fund)
	require.NoError(t, err)

	for name, script := range map[string][]byte{"bridge": f.noteScript, "fund": fundScript} {
		// fees 1,300 equal V
		d, err := sendtx.ParseDeposit(f.tx(wire.NewTxOut(1_300, f.bridge), wire.NewTxOut(0, script)),
			[][]byte{f.bridge}, nil)
		require.ErrorIs(t, err, sendtx.ErrNothingToBridge, name)
		require.ErrorIs(t, err, sendtx.ErrInvalidDeposit, name)
		require.NotErrorIs(t, err, sendtx.ErrFeesExceedValue, name, "equal is not exceeding")
		require.Nil(t, d, name)

		// fees above V are a kind of the same
		_, err = sendtx.ParseDeposit(f.tx(wire.NewTxOut(1_299, f.bridge), wire.NewTxOut(0, script)),
			[][]byte{f.bridge}, nil)
		require.ErrorIs(t, err, sendtx.ErrNothingToBridge, name)
		require.ErrorIs(t, err, sendtx.ErrFeesExceedValue, name)

		// one satoshi to bridge is enough
		d, err = sendtx.ParseDeposit(f.tx(wire.NewTxOut(1_301, f.bridge), wire.NewTxOut(0, script)),
			[][]byte{f.bridge}, nil)
		require.NoError(t, err, name)
		require.EqualValues(t, 1, d.BridgedAmount, name)
	}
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

	tx := f.tx(wire.NewTxOut(2*sendtx.MaxFee+1, f.bridge), wire.NewTxOut(0, script))
	d, err := sendtx.ParseDeposit(tx, [][]byte{f.bridge}, nil)
	require.NoError(t, err)
	require.EqualValues(t, 1, d.BridgedAmount)

	tx = f.tx(wire.NewTxOut(2*sendtx.MaxFee, f.bridge), wire.NewTxOut(0, script))
	_, err = sendtx.ParseDeposit(tx, [][]byte{f.bridge}, nil)
	require.ErrorIs(t, err, sendtx.ErrNothingToBridge)

	tx = f.tx(wire.NewTxOut(2*sendtx.MaxFee-1, f.bridge), wire.NewTxOut(0, script))
	_, err = sendtx.ParseDeposit(tx, [][]byte{f.bridge}, nil)
	require.ErrorIs(t, err, sendtx.ErrFeesExceedValue)

	tx = f.tx(wire.NewTxOut(-1, f.bridge), wire.NewTxOut(0, script))
	_, err = sendtx.ParseDeposit(tx, [][]byte{f.bridge}, nil)
	require.ErrorIs(t, err, sendtx.ErrFeesExceedValue, "negative value")
}

// TestParseDepositHiddenSecondNote: a note behind another opcode or push is still a SKY output,
// so the deposit is refused instead of the hidden note being ignored.
func TestParseDepositHiddenSecondNote(t *testing.T) {
	t.Parallel()

	f := newDepositFixture(t)
	payload := f.noteScript[1:] // push opcode and note

	hidden := map[string][]byte{
		"OP_0 then note":        append([]byte{txscript.OP_RETURN, txscript.OP_0}, payload...),
		"OP_1 then note":        append([]byte{txscript.OP_RETURN, txscript.OP_1}, payload...),
		"foreign push first":    append([]byte{txscript.OP_RETURN, 2, 'h', 'i'}, payload...),
		"note then trailing":    append(bytes.Clone(f.noteScript), txscript.OP_0),
		"magic mid-push":        append([]byte{txscript.OP_RETURN, 8}, "xxxxSKYx"...),
		"magic after OP_NOP":    append([]byte{txscript.OP_RETURN, txscript.OP_NOP, 3}, "SKY"...),
		"magic in PUSHDATA1":    append([]byte{txscript.OP_RETURN, txscript.OP_PUSHDATA1, 4, 'z'}, "SKY"...),
		"magic split in pushes": {txscript.OP_RETURN, 1, 'S', 2, 'K', 'Y'}, // not contiguous: not a candidate
	}

	for name, script := range hidden {
		tx := f.tx(wire.NewTxOut(f.bridgeValue, f.bridge), wire.NewTxOut(0, f.noteScript), wire.NewTxOut(0, script))
		d, err := sendtx.ParseDeposit(tx, [][]byte{f.bridge}, nil)

		if name == "magic split in pushes" {
			require.NoError(t, err, name)
			require.NotNil(t, d)

			continue
		}

		require.ErrorIs(t, err, sendtx.ErrMultipleNotes, name)
		require.Nil(t, d, name)
		require.True(t, sendtx.IsNoteCandidate(script), name)

		// Alone, the hidden note makes the deposit invalid, not ignored.
		alone := f.tx(wire.NewTxOut(f.bridgeValue, f.bridge), wire.NewTxOut(0, script))
		_, err = sendtx.ParseDeposit(alone, [][]byte{f.bridge}, nil)
		require.ErrorIs(t, err, sendtx.ErrInvalidDeposit, name)
	}

	// The valid note itself, and an OP_RETURN of another protocol, are what they were.
	require.True(t, sendtx.IsNoteCandidate(f.noteScript))
	require.False(t, sendtx.IsNoteCandidate([]byte{txscript.OP_RETURN, 2, 'h', 'i'}))
	require.False(t, sendtx.IsNoteCandidate([]byte{txscript.OP_1, 3, 'S', 'K', 'Y'}), "not an OP_RETURN")
	require.False(t, sendtx.IsNoteCandidate(nil))
}

func TestRefundScriptFromPreviousTx(t *testing.T) {
	t.Parallel()

	f := newDepositFixture(t)

	prev := wire.NewMsgTx(2)
	prev.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: 3}, nil, nil))
	prev.AddTxOut(wire.NewTxOut(1_000, f.bridge))
	prev.AddTxOut(wire.NewTxOut(60_000, f.userScript))
	prev.AddTxOut(wire.NewTxOut(0, f.noteScript))

	tx := f.valid()
	tx.TxIn[0].PreviousOutPoint = wire.OutPoint{Hash: prev.TxHash(), Index: 1}

	got, err := sendtx.RefundScript(tx, prev)
	require.NoError(t, err)
	require.Equal(t, f.userScript, got)

	// The same answer as ParseDeposit gives for that prevout.
	d, err := sendtx.ParseDeposit(tx, [][]byte{f.bridge}, prev.TxOut[1].PkScript)
	require.NoError(t, err)
	require.Equal(t, got, d.RefundScript)

	// A non-standard prevout script is no refund script, and no error.
	tx.TxIn[0].PreviousOutPoint.Index = 2
	got, err = sendtx.RefundScript(tx, prev)
	require.NoError(t, err)
	require.Nil(t, got)

	// A rejected deposit still has one.
	bad := f.tx(wire.NewTxOut(f.bridgeValue, f.bridge))
	bad.TxIn[0].PreviousOutPoint = wire.OutPoint{Hash: prev.TxHash(), Index: 1}

	_, err = sendtx.ParseDeposit(bad, [][]byte{f.bridge}, nil)
	require.ErrorIs(t, err, sendtx.ErrNoNote)

	got, err = sendtx.RefundScript(bad, prev)
	require.NoError(t, err)
	require.Equal(t, f.userScript, got)

	// The previous transaction must be the one the first input spends.
	other := wire.NewMsgTx(2)
	other.AddTxOut(wire.NewTxOut(1, f.userScript))

	for name, args := range map[string][2]*wire.MsgTx{
		"another tx":      {bad, other},
		"nil prev":        {bad, nil},
		"nil tx":          {nil, prev},
		"no inputs":       {wire.NewMsgTx(2), prev},
		"index too large": {withPrevIndex(bad, 3), prev},
	} {
		got, err := sendtx.RefundScript(args[0], args[1])
		require.ErrorIs(t, err, sendtx.ErrPrevTxMismatch, name)
		require.Nil(t, got, name)
	}

	// The result does not alias the transaction.
	got, err = sendtx.RefundScript(bad, prev)
	require.NoError(t, err)

	got[2] ^= 0xff

	require.Equal(t, f.userScript, prev.TxOut[1].PkScript)
}

func FuzzParseDeposit(f *testing.F) {
	fx := newDepositFixtureTB(f)
	other := fx.noteScript

	f.Add(fx.noteScript, []byte{}, int64(50_000), fx.userScript)
	f.Add(fx.noteScript, fx.noteScript, int64(50_000), []byte{})
	f.Add(append([]byte{txscript.OP_RETURN, txscript.OP_0}, other[1:]...), fx.noteScript, int64(1_301), fx.userScript)
	f.Add([]byte{txscript.OP_RETURN, 3, 'S', 'K', 'Y'}, []byte{}, int64(0), []byte{})
	f.Add(fx.noteScript, fx.bridge, int64(-1), fx.bridge)

	f.Fuzz(func(t *testing.T, script1, script2 []byte, value int64, prevout []byte) {
		tx := wire.NewMsgTx(2)
		tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: 1}, nil, nil))
		tx.AddTxOut(wire.NewTxOut(value, fx.bridge))
		tx.AddTxOut(wire.NewTxOut(0, script1))
		tx.AddTxOut(wire.NewTxOut(0, script2))

		d, err := sendtx.ParseDeposit(tx, [][]byte{fx.bridge}, prevout)
		if err != nil {
			require.ErrorIs(t, err, sendtx.ErrInvalidDeposit)
			require.Nil(t, d)

			return
		}

		// A valid deposit has exactly one note candidate, which parses and round-trips, and
		// exactly one bridge output.
		candidates := 0

		for _, out := range tx.TxOut {
			if sendtx.IsNoteCandidate(out.PkScript) {
				candidates++
			}
		}

		require.Equal(t, 1, candidates)
		require.Equal(t, 0, d.BridgeOutput)
		require.NotEqual(t, 0, d.NoteOutput)

		again, err := sendtx.NoteScript(d.Note)
		require.NoError(t, err)
		require.Equal(t, tx.TxOut[d.NoteOutput].PkScript, again)

		require.Equal(t, value, d.Value)
		require.Positive(t, d.BridgedAmount)
		require.Equal(t, value, d.BridgedAmount+int64(d.Note.BridgingFee+d.Note.OperationFee))

		if d.RefundScript != nil {
			require.True(t, sendtx.IsStandardRefundScript(d.RefundScript))
			require.Equal(t, prevout, d.RefundScript)
		}
	})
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

func withPrevIndex(tx *wire.MsgTx, index uint32) *wire.MsgTx {
	c := tx.Copy()
	c.TxIn[0].PreviousOutPoint.Index = index

	return c
}
