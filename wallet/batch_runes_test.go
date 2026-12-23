package wallet

import (
	"bytes"
	"testing"

	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/runes"
)

var testRune = runes.RuneID{Block: 840_000, Tx: 3}

// Outputs of the fixture: bridging change 0, tag 1, receivers 2 and 3, runes change 4, fee change 5,
// runestone 6.
const (
	runesReceiver1 = 2
	runesReceiver2 = 3
	runesChange    = 4
	runesFeeChange = 5
	runesStone     = 6
)

// newRunesFixture is a batch with inputs bridging, fee, bridging. The runes are at the inputs 0 (600) and
// 2 (400, more than 64 bits with high set); the receivers get 100 and 250.
func newRunesFixture(tb testing.TB) *batchFixture {
	tb.Helper()

	f := buildBatchFixture(tb, 4, 2, 1, true)
	b := f.batch

	for _, script := range [][]byte{
		P2TRPkScript(f.wallets[0].MultiSig.PublicKey()), P2TRPkScript(f.wallets[1].MultiSig.PublicKey()),
		b.Bridge.PkScript(), b.Fee.PkScript(),
	} {
		b.Tx.AddTxOut(wire.NewTxOut(330, script))
	}

	b.Tx.AddTxOut(wire.NewTxOut(0, nil))

	b.Runes = &BatchRunes{
		ID:      testRune,
		Amounts: []runes.Uint128{runes.NewUint128(600), {}, {Lo: 400, Hi: 1}},
	}

	setStone(tb, b, testStone())
	require.NoError(tb, b.Validate())

	return f
}

func testStone() *runes.Runestone {
	pointer := uint32(runesChange)

	return &runes.Runestone{
		Edicts: []runes.Edict{
			{ID: testRune, Amount: runes.NewUint128(100), Output: runesReceiver1},
			{ID: testRune, Amount: runes.NewUint128(250), Output: runesReceiver2},
		},
		Pointer: &pointer,
	}
}

func setStone(tb testing.TB, b *Batch, stone *runes.Runestone) {
	tb.Helper()

	script, err := stone.Script()
	require.NoError(tb, err)

	b.Tx.TxOut[runesStone].PkScript = script
}

func TestBatchRunesRecord(t *testing.T) {
	t.Parallel()

	f := newRunesFixture(t)

	record, err := EncodeBatch(f.batch)
	require.NoError(t, err)
	require.EqualValues(t, BatchRecordVersionRunes, record[0])

	decoded, err := DecodeBatch(record)
	require.NoError(t, err)
	require.Equal(t, f.batch.Runes, decoded.Runes)
	require.Equal(t, f.batch.TxHash(), decoded.TxHash())
	require.Equal(t, f.batch.Runes, f.batch.clone().Runes)

	again, err := EncodeBatch(decoded)
	require.NoError(t, err)
	require.Equal(t, record, again)

	// every cut is refused, except the one that leaves out cancel_b
	var cancel bytes.Buffer

	require.NoError(t, f.batch.Cancel.SerializeNoWitness(&cancel))

	for n := range record {
		if n != len(record)-cancel.Len() {
			_, err := DecodeBatch(record[:n])
			require.ErrorIs(t, err, ErrInvalidBatch, "%d bytes", n)
		}
	}

	// other balances are another record, so validators with different trackers do not agree on it
	f.batch.Runes.Amounts[0] = runes.NewUint128(601)

	other, err := EncodeBatch(f.batch)
	require.NoError(t, err)
	require.NotEqual(t, record, other)

	for _, w := range f.witnesses(t, []int{0}) {
		raw, err := w.Encode()
		require.NoError(t, err)
		require.NoError(t, VerifyBatchWitness(record, raw, w.PubKey))
	}
}

func TestBatchWithoutRunesKeepsVersion1(t *testing.T) {
	t.Parallel()

	record, err := EncodeBatch(newBatchFixture(t, 4, 2, 1, true).batch)
	require.NoError(t, err)
	require.EqualValues(t, BatchRecordVersion, record[0])
}

func TestReadRunesRefuses(t *testing.T) {
	t.Parallel()

	var valid bytes.Buffer

	require.NoError(t, newRunesFixture(t).batch.Runes.write(&valid))

	// id (12), count (1), index (1), amount (16), index (1), amount (16)
	require.Len(t, valid.Bytes(), 47)

	set := func(at int, value byte) func([]byte) []byte {
		return func(b []byte) []byte {
			b[at] = value

			return b
		}
	}

	for name, change := range map[string]func([]byte) []byte{
		"no entries":       set(12, 0),
		"too many entries": set(12, 200),
		"same input twice": set(30, 0),
		"descending":       set(13, 2),
		"input not in b":   set(30, 3),
		"zero amount": func(b []byte) []byte {
			clear(b[14:30])

			return b
		},
		"index not canonical":   func(b []byte) []byte { return append(append(b[:13:13], 0xfd, 0, 0), b[14:]...) },
		"amount is cut":         func(b []byte) []byte { return b[:46] },
		"only a part of the id": func(b []byte) []byte { return b[:11] },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := readRunes(&recordReader{data: change(bytes.Clone(valid.Bytes()))}, 3)
			require.ErrorIs(t, err, ErrInvalidBatch)
		})
	}
}

func TestValidateRunesRefuses(t *testing.T) {
	t.Parallel()

	stone := func(change func(*runes.Runestone)) func(*testing.T, *Batch) {
		return func(t *testing.T, b *Batch) {
			t.Helper()

			s := testStone()
			change(s)
			setStone(t, b, s)
		}
	}
	output := func(n uint32) func(*testing.T, *Batch) {
		return stone(func(s *runes.Runestone) { s.Edicts[1].Output = n })
	}
	pointer := func(n uint32) func(*testing.T, *Batch) {
		return stone(func(s *runes.Runestone) { s.Pointer = &n })
	}
	script := func(script ...byte) func(*testing.T, *Batch) {
		return func(_ *testing.T, b *Batch) { b.Tx.TxOut[runesStone].PkScript = script }
	}

	for name, tc := range map[string]struct {
		change  func(*testing.T, *Batch)
		message string
	}{
		"cenotaph":               {script(txscript.OP_RETURN, txscript.OP_13, txscript.OP_1), "cenotaph"},
		"no runestone":           {script(txscript.OP_RETURN), "no runestone"},
		"runestone, no runes":    {func(_ *testing.T, b *Batch) { b.Runes = nil }, "without runes at the inputs"},
		"all amounts are zero":   {func(_ *testing.T, b *Batch) { clear(b.Runes.Amounts) }, "no input has runes"},
		"an amount is missing":   {func(_ *testing.T, b *Batch) { b.Runes.Amounts = b.Runes.Amounts[:2] }, "3 inputs and 2"},
		"no rune id":             {func(_ *testing.T, b *Batch) { b.Runes.ID = runes.RuneID{} }, "rune id"},
		"record of another rune": {func(_ *testing.T, b *Batch) { b.Runes.ID.Tx++ }, "for the rune"},
		"mint":                   {stone(func(s *runes.Runestone) { s.Mint = &testRune }), "mints"},
		"no pointer":             {stone(func(s *runes.Runestone) { s.Pointer = nil }), "pointer"},
		"pointer to OP_RETURN":   {pointer(1), "pointer"},
		"pointer to a receiver":  {pointer(runesReceiver1), "pointer"},
		"pointer to the fee":     {pointer(runesFeeChange), "pointer"},
		"edict for all outputs":  {output(runesStone + 1), "all outputs"},
		"edict for OP_RETURN":    {output(1), "not a P2TR output of a receiver"},
		"edict for the change":   {output(0), "not a P2TR output of a receiver"},
		"edict for the fee":      {output(runesFeeChange), "not a P2TR output of a receiver"},
		"two edicts, one output": {output(runesReceiver1), "two edicts"},
		"edict without amount":   {stone(func(s *runes.Runestone) { s.Edicts[0].Amount = runes.Uint128{} }), "means all"},
		"receivers get too little": {func(_ *testing.T, b *Batch) {
			b.Runes.Amounts = []runes.Uint128{runes.NewUint128(300), {}, {}}
		}, "gets 200 of the rune instead of 250"},
		"more than 128 bits": {func(_ *testing.T, b *Batch) {
			b.Runes.Amounts[0] = runes.Uint128{Lo: 1<<64 - 1, Hi: 1<<64 - 1}
		}, "invalid batch"},
		"cancel_b with a runestone": {func(_ *testing.T, b *Batch) {
			b.Cancel.AddTxOut(wire.NewTxOut(0, []byte{txscript.OP_RETURN, txscript.OP_13}))
		}, "cancel_b has a runestone"},
		"cancel_b moves runes of the fee address": {func(_ *testing.T, b *Batch) {
			b.Runes.Amounts[1] = runes.NewUint128(5)
			b.Cancel.TxOut[0].PkScript = b.Bridge.PkScript()
		}, "away from the fee address"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			b := newRunesFixture(t).batch
			tc.change(t, b)

			err := b.Validate()
			require.ErrorIs(t, err, ErrInvalidBatch)
			require.ErrorContains(t, err, tc.message)

			_, err = EncodeBatch(b)
			require.ErrorIs(t, err, ErrInvalidBatch)
		})
	}
}

// Somebody can send runes to the fee address, and cancel_b has to spend them. They stay there.
func TestValidateRunesAtTheFeeAddress(t *testing.T) {
	t.Parallel()

	b := newRunesFixture(t).batch
	b.Runes.Amounts[1] = runes.NewUint128(5)

	require.NoError(t, b.Validate())
}

// BenchmarkDecodeBatchRunes shows what the runes add to the decoding of a large batch: the precompile of
// Blade pays for it with its base gas.
func BenchmarkDecodeBatchRunes(b *testing.B) {
	const receivers = 150

	batch := newRunesFixture(b).batch
	pointer := uint32(runesChange)
	stone := &runes.Runestone{Pointer: &pointer}

	for range receivers {
		batch.Tx.AddTxOut(wire.NewTxOut(330, batch.Tx.TxOut[runesReceiver1].PkScript))
		stone.Edicts = append(stone.Edicts, runes.Edict{
			ID: testRune, Amount: runes.NewUint128(1), Output: uint32(len(batch.Tx.TxOut) - 1),
		})
	}

	setStone(b, batch, stone)

	withRunes, err := EncodeBatch(batch)
	require.NoError(b, err)

	batch.Runes = nil
	batch.Tx.TxOut[runesStone].PkScript = append([]byte{txscript.OP_RETURN}, batch.Tx.TxOut[runesStone].PkScript[2:]...)

	without, err := EncodeBatch(batch)
	require.NoError(b, err)

	for name, record := range map[string][]byte{"runes": withRunes, "plain": without} {
		b.Run(name, func(b *testing.B) {
			for range b.N {
				if _, err := DecodeBatch(record); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
