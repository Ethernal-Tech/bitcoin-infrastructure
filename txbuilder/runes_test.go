package txbuilder_test

import (
	"bytes"
	"math/rand/v2"
	"testing"

	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/runes"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
)

var bridgedRune = runes.RuneID{Block: 840_000, Tx: 3}

func amount(n uint64) runes.Uint128 { return runes.NewUint128(n) }

// addRuneUtxos adds bridging UTXOs of the postage with the given amounts of the rune to the parameters.
func addRuneUtxos(p *txbuilder.BatchParams, amounts ...uint64) []provider.Utxo {
	if p.Runes == nil {
		p.Runes = &txbuilder.RunesParams{ID: bridgedRune, Balances: map[wire.OutPoint]runes.Uint128{}}
	}

	utxos := testUtxos("runes", len(amounts), txbuilder.RunePostage)
	for i, u := range utxos {
		p.Runes.Balances[u.OutPoint] = amount(amounts[i])
	}

	p.BridgingUtxos = append(p.BridgingUtxos, utxos...)

	return utxos
}

// bridgingLoss is what the bridging address pays in satoshis.
func bridgingLoss(b *wallet.Batch) int64 {
	var loss int64

	for i, group := range b.Groups {
		if group == wallet.GroupBridging {
			loss += b.Amounts[i]
		}
	}

	for _, out := range b.Tx.TxOut {
		if bytes.Equal(out.PkScript, b.Bridge.PkScript()) {
			loss -= out.Value
		}
	}

	return loss
}

// AD-1269: a mixed batch has the outputs of the design in their order and gives each its runes.
func TestBuildBatchMixedLayout(t *testing.T) {
	t.Parallel()

	p := payoutParams(t)
	utxos := addRuneUtxos(&p, 50, 700, 300)
	p.Runes.Receivers = []txbuilder.RuneReceiver{
		{PkScript: p2tr(0xee), Amount: amount(400)},
		{PkScript: p2tr(0xdd), Amount: amount(100)},
		{PkScript: p2tr(0xee), Amount: amount(250)},
	}

	b := mustBuild(t, p)

	// 750 are needed: the two largest
	require.False(t, spends(b.Tx, utxos[0].OutPoint))
	require.True(t, spends(b.Tx, utxos[1].OutPoint))
	require.True(t, spends(b.Tx, utxos[2].OutPoint))

	bridge, fee := p.Bridge.PkScript(), p.Fee.PkScript()
	outs := b.Tx.TxOut
	require.Len(t, outs, 10)

	for i, script := range [][]byte{
		p2tr(0xbb), p2wpkh(0xaa), p2tr(0xdd), p2tr(0xee), bridge, bridge, fee, txbuilder.AnchorScript(),
	} {
		if i < 2 { // the receivers of bitcoin are sorted by script
			require.Contains(t, [][]byte{p2tr(0xbb), p2wpkh(0xaa)}, outs[i].PkScript)
		} else {
			require.Equal(t, script, outs[i].PkScript, "output %d", i)
		}
	}

	require.EqualValues(t, 330, outs[2].Value)
	require.EqualValues(t, 330, outs[3].Value)
	require.EqualValues(t, 330, outs[4].Value)
	require.Equal(t, txbuilder.BatchTagScript(p.BatchID), outs[9].PkScript)

	stone, cenotaph := runes.Decipher(b.Tx)
	require.Nil(t, cenotaph)
	require.Equal(t, []runes.Edict{
		{ID: bridgedRune, Amount: amount(100), Output: 2}, {ID: bridgedRune, Amount: amount(650), Output: 3},
	}, stone.Edicts)
	require.EqualValues(t, 4, *stone.Pointer)

	// the bridging address pays the receivers with their postage and the fee receivers, not the network fee
	require.EqualValues(t, 75_000+2*330+2_000, bridgingLoss(b))

	cancelStone, cancelCenotaph := runes.Decipher(b.Cancel)
	require.Nil(t, cancelStone)
	require.Nil(t, cancelCenotaph)
}

// AD-1269: a batch that pays no runes spends no UTXO with runes and is the same as without the rune.
func TestBuildBatchWithoutRuneReceivers(t *testing.T) {
	t.Parallel()

	p := payoutParams(t)
	want := mustBuild(t, p)

	addRuneUtxos(&p, 50, 700)
	require.Equal(t, encoded(t, want), encoded(t, mustBuild(t, p)))

	consolidated, err := txbuilder.BuildConsolidation(p, 0)
	require.NoError(t, err)
	require.Len(t, consolidated.Tx.TxIn, 4, "the three plain UTXOs and the fee input")
}

// AD-1269: UTXOs with runes that have to be spent (refunds, mistakes at the fee address) are spent with a
// runestone, also when nobody gets runes.
func TestBuildBatchReturnsTheRunesOfOtherInputs(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(*txbuilder.BatchParams) wire.OutPoint{
		"reserved": func(p *txbuilder.BatchParams) wire.OutPoint {
			p.ReservedBridgingInputs = []provider.Utxo{testUtxo("reserved", 0, 500)}

			return p.ReservedBridgingInputs[0].OutPoint
		},
		"required fee input": func(p *txbuilder.BatchParams) wire.OutPoint {
			p.RequiredFeeInputs = []provider.Utxo{testUtxo("required", 0, 500)}

			return p.RequiredFeeInputs[0].OutPoint
		},
		"fee input": func(p *txbuilder.BatchParams) wire.OutPoint { return p.FeeUtxos[0].OutPoint },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p := payoutParams(t)
			op := change(&p)
			p.Runes = &txbuilder.RunesParams{ID: bridgedRune, Balances: map[wire.OutPoint]runes.Uint128{op: amount(9)}}

			b := mustBuild(t, p)
			result, err := runes.Simulate(b.Tx, map[wire.OutPoint]runes.Balances{op: {bridgedRune: amount(9)}}, runes.ChainEffects{})
			require.NoError(t, err)
			require.Equal(t, runes.Balances{bridgedRune: amount(9)}, result.Outputs[2])
			require.Equal(t, p.Bridge.PkScript(), b.Tx.TxOut[2].PkScript)
			require.EqualValues(t, 77_000, bridgingLoss(b))
		})
	}
}

func TestBuildBatchRuneErrors(t *testing.T) {
	t.Parallel()

	receiver := txbuilder.RuneReceiver{PkScript: p2tr(0xee), Amount: amount(100)}

	for name, tc := range map[string]struct {
		change func(*txbuilder.BatchParams)
		err    error
	}{
		"too few runes":  {func(p *txbuilder.BatchParams) { p.Runes.Receivers[0].Amount = amount(1_001) }, txbuilder.ErrInsufficientRunes},
		"not P2TR":       {func(p *txbuilder.BatchParams) { p.Runes.Receivers[0].PkScript = p2wpkh(1) }, txbuilder.ErrNonStandardScript},
		"no amount":      {func(p *txbuilder.BatchParams) { p.Runes.Receivers[0].Amount = amount(0) }, txbuilder.ErrInvalidParams},
		"to the bridge":  {func(p *txbuilder.BatchParams) { p.Runes.Receivers[0].PkScript = p.Bridge.PkScript() }, txbuilder.ErrInvalidParams},
		"runestone size": {func(p *txbuilder.BatchParams) { p.Runes.MaxRunestoneSize = 10 }, txbuilder.ErrTooManyOutputs},
		"batch size": {func(p *txbuilder.BatchParams) {
			for i := range 200 {
				script := append([]byte{txscript.OP_1, 32}, bytes.Repeat([]byte{byte(i)}, 32)...)
				p.Runes.Receivers = append(p.Runes.Receivers, txbuilder.RuneReceiver{PkScript: script, Amount: amount(1)})
			}
		}, txbuilder.ErrTooManyOutputs},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p := payoutParams(t)
			addRuneUtxos(&p, 700, 300)
			p.Runes.Receivers = []txbuilder.RuneReceiver{receiver}
			tc.change(&p)

			_, err := txbuilder.BuildBatch(p)
			require.ErrorIs(t, err, tc.err)
		})
	}
}

// AD-1269: whatever the UTXOs and the receivers are, the result does not depend on their order, passes the
// allocation check and costs the bridging address exactly the payments.
func TestBuildBatchRandomRunes(t *testing.T) {
	t.Parallel()

	built := 0

	for i := range uint64(300) {
		rng := rand.New(rand.NewPCG(i, 1))
		p := payoutParams(t)
		p.BridgingUtxos = testUtxos("bridge", 1+rng.IntN(8), 1+rng.Int64N(80_000))

		amounts := make([]uint64, 1+rng.IntN(6))
		for j := range amounts {
			amounts[j] = rng.Uint64N(1_000) // some have none
		}

		addRuneUtxos(&p, amounts...)

		want := int64(77_000)

		for j := range rng.IntN(5) {
			p.Runes.Receivers = append(p.Runes.Receivers, txbuilder.RuneReceiver{
				PkScript: p2tr(byte(0xc0 + j)), Amount: amount(1 + rng.Uint64N(500)),
			})
			want += txbuilder.RunePostage
		}

		b, err := txbuilder.BuildBatch(p)
		if err != nil {
			continue // not enough of the rune or of bitcoin
		}

		built++

		require.Equal(t, want, bridgingLoss(b))
		require.NoError(t, txbuilder.CheckRuneAllocation(b, p.Runes))

		p.BridgingUtxos = shuffled(i, p.BridgingUtxos)
		p.Runes.Receivers = shuffled(i, p.Runes.Receivers)
		require.Equal(t, encoded(t, b), encoded(t, mustBuild(t, p)))
	}

	require.Greater(t, built, 100)
}

func TestBuildRunesConsolidation(t *testing.T) {
	t.Parallel()

	p := payoutParams(t)
	_, err := txbuilder.BuildRunesConsolidation(p, 0)
	require.ErrorIs(t, err, txbuilder.ErrInvalidParams)

	utxos := addRuneUtxos(&p, 50, 700, 300)
	p.Runes.Receivers = []txbuilder.RuneReceiver{{PkScript: p2tr(0xee), Amount: amount(1)}} // ignored

	b, err := txbuilder.BuildRunesConsolidation(p, 0)
	require.NoError(t, err)
	require.Len(t, b.Tx.TxIn, 4)
	require.Zero(t, bridgingLoss(b))
	require.Len(t, b.Tx.TxOut, 6) // runes, change, fee change, anchor, runestone, tag
	require.EqualValues(t, 330, b.Tx.TxOut[0].Value)
	require.EqualValues(t, 660, b.Tx.TxOut[1].Value)

	// the largest amounts are merged first
	b, err = txbuilder.BuildRunesConsolidation(p, 2)
	require.NoError(t, err)
	require.False(t, spends(b.Tx, utxos[0].OutPoint))
}

// AD-1269: one batch per way in which the allocation can be wrong.
func TestCheckRuneAllocationRefuses(t *testing.T) {
	t.Parallel()

	stoneIndex := func(tx *wire.MsgTx) int { return len(tx.TxOut) - 2 }

	// rewrite replaces the runestone of the batch by a changed one
	rewrite := func(change func(*runes.Runestone)) func(*testing.T, *wallet.Batch, *txbuilder.RunesParams) {
		return func(t *testing.T, b *wallet.Batch, _ *txbuilder.RunesParams) {
			t.Helper()

			stone, _ := runes.Decipher(b.Tx)
			change(stone)

			script, err := stone.Script()
			require.NoError(t, err)

			b.Tx.TxOut[stoneIndex(b.Tx)].PkScript = script
		}
	}
	ptr := func(n uint32) *uint32 { return &n }

	// outputs: bitcoin receivers 0 and 1, rune receivers 2 and 3, runes 4, change 5, fee change 6, anchor 7,
	// runestone 8, tag 9
	for name, tc := range map[string]struct {
		change  func(*testing.T, *wallet.Batch, *txbuilder.RunesParams)
		message string
	}{
		"cenotaph": {func(_ *testing.T, b *wallet.Batch, _ *txbuilder.RunesParams) {
			b.Tx.TxOut[stoneIndex(b.Tx)].PkScript = []byte{txscript.OP_RETURN, txscript.OP_13, txscript.OP_1}
		}, "cenotaph"},
		"no runestone": {func(_ *testing.T, b *wallet.Batch, _ *txbuilder.RunesParams) {
			b.Tx.TxOut[stoneIndex(b.Tx)].PkScript = []byte{txscript.OP_RETURN}
		}, "no runestone"},
		"mint":               {rewrite(func(s *runes.Runestone) { s.Mint = &runes.RuneID{Block: 1, Tx: 1} }), "mints"},
		"edict to all":       {rewrite(func(s *runes.Runestone) { s.Edicts[1].Output = 10 }), "all outputs"},
		"edict to OP_RETURN": {rewrite(func(s *runes.Runestone) { s.Edicts[1].Output = 9 }), "not a P2TR output of a receiver"},
		"edict of all runes": {rewrite(func(s *runes.Runestone) { s.Edicts[1].Amount = amount(0) }), "means all"},
		"edict of another rune": {rewrite(func(s *runes.Runestone) {
			s.Edicts[1].ID = runes.RuneID{Block: 850_000, Tx: 1}
		}), "edict 1 is for the rune"},
		"no pointer":            {rewrite(func(s *runes.Runestone) { s.Pointer = nil }), "pointer"},
		"pointer to OP_RETURN":  {rewrite(func(s *runes.Runestone) { s.Pointer = ptr(9) }), "pointer"},
		"pointer to a receiver": {rewrite(func(s *runes.Runestone) { s.Pointer = ptr(0) }), "pointer"},
		"pointer to the fee":    {rewrite(func(s *runes.Runestone) { s.Pointer = ptr(6) }), "pointer"},
		"receiver gets less":    {rewrite(func(s *runes.Runestone) { s.Edicts[0].Amount = amount(99) }), "instead of"},
		"receiver gets more":    {rewrite(func(s *runes.Runestone) { s.Edicts[0].Amount = amount(101) }), "instead of"},
		"receiver gets nothing": {rewrite(func(s *runes.Runestone) { s.Edicts = s.Edicts[:1] }), "get nothing"},
		"anchor gets runes":     {rewrite(func(s *runes.Runestone) { s.Edicts[1].Output = 7 }), "not a P2TR output of a receiver"},
		"fee change gets runes": {rewrite(func(s *runes.Runestone) { s.Edicts[1].Output = 6 }), "not a P2TR output of a receiver"},
		"change gets runes":     {rewrite(func(s *runes.Runestone) { s.Edicts[1].Output = 5 }), "not a P2TR output of a receiver"},
		"bitcoin receiver gets runes": {rewrite(func(s *runes.Runestone) {
			s.Edicts[1].Output = 1
		}), "not a receiver"},
		"inputs have less": {func(_ *testing.T, _ *wallet.Batch, p *txbuilder.RunesParams) {
			for op := range p.Balances {
				p.Balances[op] = amount(200)
			}
		}, "other runes at its inputs"},
		"runestone without runes": {func(_ *testing.T, b *wallet.Batch, p *txbuilder.RunesParams) {
			p.Balances = nil
			p.Receivers = nil
			b.Runes = nil
		}, "without runes at the inputs"},
		"receivers without runes": {func(_ *testing.T, b *wallet.Batch, p *txbuilder.RunesParams) {
			p.Balances = nil
			b.Runes = nil
			b.Tx.TxOut[stoneIndex(b.Tx)].PkScript = []byte{txscript.OP_RETURN}
		}, "get nothing"},
		"cancel with a runestone": {func(_ *testing.T, b *wallet.Batch, _ *txbuilder.RunesParams) {
			b.Cancel.TxOut[2].PkScript = []byte{txscript.OP_RETURN, txscript.OP_13}
		}, "cancel"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p := payoutParams(t)
			addRuneUtxos(&p, 700)
			p.Runes.Receivers = []txbuilder.RuneReceiver{
				{PkScript: p2tr(0xdd), Amount: amount(100)}, {PkScript: p2tr(0xee), Amount: amount(250)},
			}

			b := mustBuild(t, p)
			require.NoError(t, txbuilder.CheckRuneAllocation(b, p.Runes))

			tc.change(t, b, p.Runes)

			err := txbuilder.CheckRuneAllocation(b, p.Runes)
			require.ErrorIs(t, err, txbuilder.ErrRuneAllocation)
			require.ErrorContains(t, err, tc.message)
		})
	}
}
