package sendtx_test

import (
	"math/rand/v2"
	"testing"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/runes"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/sendtx"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
)

var (
	bridgedRune = runes.RuneID{Block: 840_000, Tx: 3}
	otherRune   = runes.RuneID{Block: 840_001, Tx: 1}
)

type runesFixture struct {
	bridgingFixture

	dto sendtx.RunesBridgingTxDto
}

// newRunesFixture has UTXOs with 100 and 700 of the rune, the second one with another rune too, one with
// only the other rune and one without runes, in this order.
func newRunesFixture(t *testing.T, kind string) runesFixture {
	t.Helper()

	f := newBridgingFixture(t, kind)
	f.prov.setUTXOs(f.userScript, 600, 700, 900_000, 50_000)

	f.dto.Amount = 0

	return runesFixture{bridgingFixture: f, dto: sendtx.RunesBridgingTxDto{
		BridgingTxDto: f.dto,
		RuneID:        bridgedRune,
		RuneAmount:    runes.NewUint128(300),
		RuneUtxos: map[wire.OutPoint]runes.Balances{
			f.prov.utxos[0].OutPoint: {bridgedRune: runes.NewUint128(100)},
			f.prov.utxos[1].OutPoint: {bridgedRune: runes.NewUint128(700), otherRune: runes.NewUint128(5)},
			f.prov.utxos[2].OutPoint: {otherRune: runes.NewUint128(8)},
		},
	}}
}

// AD-1269: the bridge gets the requested amount, the rest and the other runes stay with the user.
func TestCreateRunesBridgingTx(t *testing.T) {
	t.Parallel()

	for _, kind := range []string{"p2tr", "p2wpkh", "p2sh"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()

			f := newRunesFixture(t, kind)

			res, err := sendtx.CreateRunesBridgingTx(t.Context(), f.prov, f.dto)
			require.NoError(t, err)

			tx := res.Packet.UnsignedTx
			require.Len(t, tx.TxIn, 2)
			require.Equal(t, f.prov.utxos[1].OutPoint, tx.TxIn[0].PreviousOutPoint)
			require.Equal(t, f.prov.utxos[3].OutPoint, tx.TxIn[1].PreviousOutPoint, "a UTXO with other runes pays no fee")

			result, err := runes.Simulate(tx, f.dto.RuneUtxos, runes.ChainEffects{})
			require.NoError(t, err)
			require.Equal(t, runes.Balances{bridgedRune: runes.NewUint128(300)}, result.Outputs[sendtx.BridgeOutputIndex])
			require.Equal(t, runes.Balances{bridgedRune: runes.NewUint128(400), otherRune: runes.NewUint128(5)},
				result.Outputs[sendtx.RunesChangeOutputIndex])
			require.Equal(t, f.userScript, tx.TxOut[sendtx.RunesChangeOutputIndex].PkScript)
			require.Empty(t, result.Burned)

			// the oracle reads it as a deposit
			deposit, err := sendtx.ParseDeposit(tx, [][]byte{f.bridge}, f.userScript)
			require.NoError(t, err)
			require.EqualValues(t, txbuilder.RunePostage+1_300, deposit.Value)
			require.EqualValues(t, txbuilder.RunePostage, deposit.BridgedAmount)
			require.Equal(t, f.userScript, deposit.RefundScript)
			require.Equal(t, int64(res.VSize)*5, res.Fee)
		})
	}
}

func TestCreateRunesBridgingTxErrors(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		change  func(*runesFixture)
		message string
	}{
		"bitcoin amount":     {func(f *runesFixture) { f.dto.Amount = 1 }, "amount must be zero"},
		"no rune amount":     {func(f *runesFixture) { f.dto.RuneAmount = runes.Uint128{} }, "must be positive"},
		"too few runes":      {func(f *runesFixture) { f.dto.RuneAmount = runes.NewUint128(801) }, "insufficient runes"},
		"another rune":       {func(f *runesFixture) { f.dto.RuneID.Tx++ }, "insufficient runes"},
		"no UTXO for a fee":  {func(f *runesFixture) { f.prov.utxos = f.prov.utxos[:3] }, "insufficient funds"},
		"unconfirmed runes":  {func(f *runesFixture) { f.prov.utxos[1].Confirmed = false }, "insufficient runes"},
		"excluded rune UTXO": {func(f *runesFixture) { f.dto.ExcludedUtxos = []wire.OutPoint{f.prov.utxos[1].OutPoint} }, "insufficient runes"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newRunesFixture(t, "p2tr")
			tc.change(&f)

			_, err := sendtx.CreateRunesBridgingTx(t.Context(), f.prov, f.dto)
			require.ErrorContains(t, err, tc.message)
		})
	}
}

// AD-1269: whatever runes the user has, the bridge gets exactly the amount of the request.
func TestCreateRunesBridgingTxRandom(t *testing.T) {
	t.Parallel()

	built := 0

	for i := range uint64(300) {
		rng := rand.New(rand.NewPCG(i, 2))
		f := newRunesFixture(t, "p2tr")

		values := make([]int64, 1+rng.IntN(8))
		for j := range values {
			values[j] = 330 + rng.Int64N(5_000)
		}

		f.prov.setUTXOs(f.userScript, values...)

		f.dto.RuneUtxos = map[wire.OutPoint]runes.Balances{}

		for _, u := range f.prov.utxos {
			b := runes.Balances{}
			if rng.IntN(2) == 0 {
				b[bridgedRune] = runes.NewUint128(1 + rng.Uint64N(300))
			}

			if rng.IntN(3) == 0 {
				b[otherRune] = runes.NewUint128(1 + rng.Uint64N(300))
			}

			if len(b) > 0 {
				f.dto.RuneUtxos[u.OutPoint] = b
			}
		}

		res, err := sendtx.CreateRunesBridgingTx(t.Context(), f.prov, f.dto)
		if err != nil {
			continue // not enough of the rune or of bitcoin
		}

		built++

		result, err := runes.Simulate(res.Packet.UnsignedTx, f.dto.RuneUtxos, runes.ChainEffects{})
		require.NoError(t, err)
		require.Empty(t, result.Burned)

		for vout, balances := range result.Outputs {
			switch vout {
			case sendtx.BridgeOutputIndex:
				require.Equal(t, runes.Balances{bridgedRune: runes.NewUint128(300)}, balances)
			case sendtx.RunesChangeOutputIndex:
			default:
				require.Empty(t, balances)
			}
		}
	}

	require.Greater(t, built, 30)
}

// AD-1269: a deposit of bitcoin from a wallet with runes does not take their UTXOs, even the largest one.
func TestCreateBridgingTxKeepsExcludedUtxos(t *testing.T) {
	t.Parallel()

	f := newBridgingFixture(t, "p2tr")
	f.dto.ExcludedUtxos = []wire.OutPoint{f.prov.utxos[0].OutPoint}

	res, err := sendtx.CreateBridgingTx(t.Context(), f.prov, f.dto)
	require.NoError(t, err)
	require.Len(t, res.Packet.UnsignedTx.TxIn, 1)
	require.Equal(t, f.prov.utxos[1].OutPoint, res.Packet.UnsignedTx.TxIn[0].PreviousOutPoint)

	f.dto.ExcludedUtxos = append(f.dto.ExcludedUtxos, f.prov.utxos[1].OutPoint)
	_, err = sendtx.CreateBridgingTx(t.Context(), f.prov, f.dto)
	require.ErrorIs(t, err, txbuilder.ErrInsufficientFunds)

	addr, _ := testAddr(t, "p2tr", "receiver")
	send := sendtx.SendTxDto{
		Network: f.dto.Network, SenderAddr: f.dto.SenderAddr, ExcludedUtxos: f.dto.ExcludedUtxos,
		Receivers: []sendtx.SendReceiver{{Addr: addr, Amount: 1_000}},
	}
	_, err = sendtx.CreateSendTx(t.Context(), f.prov, send)
	require.ErrorIs(t, err, txbuilder.ErrInsufficientFunds)
}
