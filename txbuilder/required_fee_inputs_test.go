package txbuilder_test

import (
	"testing"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
)

func feeInputsOf(b *wallet.Batch) []wire.OutPoint {
	var out []wire.OutPoint

	for i, in := range b.Tx.TxIn {
		if b.Groups[i] == wallet.GroupFee {
			out = append(out, in.PreviousOutPoint)
		}
	}

	return out
}

func spends(tx *wire.MsgTx, op wire.OutPoint) bool {
	for _, in := range tx.TxIn {
		if in.PreviousOutPoint == op {
			return true
		}
	}

	return false
}

// AD-1273: a required fee input that cannot pay the batch alone is spent together with a larger
// top-up, in b and in its cancel, even with MaxFeeUtxoCount 1 (the required inputs are counted
// separately).
func TestRequiredFeeInputsAreSpentWithALargerTopUp(t *testing.T) {
	t.Parallel()

	required := testUtxo("fee-change", 1, 1_000) // far too small to pay the batch
	topUp := testUtxo("top-up", 0, 1_000_000)

	p := payoutParams(t)
	p.RequiredFeeInputs = []provider.Utxo{required}
	p.FeeUtxos = []provider.Utxo{topUp, testUtxo("other", 0, 500_000)}

	for _, maxFee := range []int{0, 1, 2} {
		p.MaxFeeUtxoCount = maxFee
		batch := mustBuild(t, p)

		require.ElementsMatch(t, []wire.OutPoint{required.OutPoint, topUp.OutPoint}, feeInputsOf(batch),
			"the required input and the largest top-up, MaxFeeUtxoCount %d", maxFee)
		require.True(t, spends(batch.Cancel, required.OutPoint), "cancel_b spends the required input too")
		require.True(t, spends(batch.Cancel, topUp.OutPoint))
		require.Len(t, batch.Cancel.TxIn, 2)
	}
}

// AD-1273: when the required input alone pays, nothing else is spent.
func TestRequiredFeeInputAloneWhenItPays(t *testing.T) {
	t.Parallel()

	required := testUtxo("fee-change", 1, 900_000)

	p := payoutParams(t)
	p.RequiredFeeInputs = []provider.Utxo{required}
	p.FeeUtxos = []provider.Utxo{testUtxo("bigger", 0, 5_000_000)} // larger, but not required

	batch := mustBuild(t, p)
	require.Equal(t, []wire.OutPoint{required.OutPoint}, feeInputsOf(batch), "not the largest: the required one")

	// without it the largest is spent, which is the old behaviour
	p.RequiredFeeInputs = nil
	require.Equal(t, []wire.OutPoint{p.FeeUtxos[0].OutPoint}, feeInputsOf(mustBuild(t, p)))
}

// AD-1273: the pool is insufficient only when required plus the allowed extras cannot pay; the
// error wraps ErrFeePoolInsufficient.
func TestRequiredFeeInputsPoolInsufficient(t *testing.T) {
	t.Parallel()

	p := payoutParams(t)
	p.RequiredFeeInputs = []provider.Utxo{testUtxo("fee-change", 1, 1_000)}
	p.FeeUtxos = []provider.Utxo{testUtxo("small", 0, 1_000)}

	_, err := txbuilder.BuildBatch(p)
	require.ErrorIs(t, err, txbuilder.ErrFeePoolInsufficient)

	p.FeeUtxos = nil

	_, err = txbuilder.BuildBatch(p)
	require.ErrorIs(t, err, txbuilder.ErrFeePoolInsufficient)
}

// AD-1273: the same inputs in any order, and the same bytes; further fee inputs fill by value then
// outpoint, the spent ones are sorted by outpoint.
func TestRequiredFeeInputsDeterminism(t *testing.T) {
	t.Parallel()

	required := []provider.Utxo{testUtxo("req-b", 0, 700), testUtxo("req-a", 3, 900), testUtxo("req-a", 1, 800)}

	p := payoutParams(t)
	p.RequiredFeeInputs = required
	p.FeeUtxos = []provider.Utxo{
		testUtxo("x", 0, 600_000), testUtxo("y", 0, 600_000), testUtxo("z", 0, 600_000), testUtxo("w", 0, 10_000),
	}
	p.MaxFeeUtxoCount = 2

	want := encoded(t, mustBuild(t, p))

	for seed := range uint64(20) {
		q := p
		q.RequiredFeeInputs = shuffled(seed, required)
		q.FeeUtxos = shuffled(seed+100, p.FeeUtxos)
		q.BridgingUtxos = shuffled(seed+200, p.BridgingUtxos)

		require.Equal(t, want, encoded(t, mustBuild(t, q)), "seed %d", seed)
	}

	batch := mustBuild(t, p)
	ins := feeInputsOf(batch)
	require.Len(t, ins, 4, "three required and one of the equal 600,000 sat UTXOs")

	// the tie between the three equal UTXOs is broken by outpoint: the same one as the lowest outpoint
	lowest := p.FeeUtxos[0]
	for _, u := range p.FeeUtxos[:3] {
		if u.OutPoint.Hash.String() < lowest.OutPoint.Hash.String() {
			lowest = u
		}
	}

	require.Contains(t, ins, lowest.OutPoint)
}

// AD-1273: invalid required inputs are refused.
func TestRequiredFeeInputsValidation(t *testing.T) {
	t.Parallel()

	good := testUtxo("fee-change", 1, 900_000)

	cases := map[string]struct {
		mutate func(*txbuilder.BatchParams)
		want   error
	}{
		"also a fee UTXO": {func(p *txbuilder.BatchParams) {
			p.FeeUtxos = append(p.FeeUtxos, good)
		}, txbuilder.ErrDuplicateUtxo},
		"also a bridging UTXO": {func(p *txbuilder.BatchParams) {
			p.BridgingUtxos = append(p.BridgingUtxos, good)
		}, txbuilder.ErrDuplicateUtxo},
		"listed twice": {func(p *txbuilder.BatchParams) {
			p.RequiredFeeInputs = []provider.Utxo{good, good}
		}, txbuilder.ErrDuplicateUtxo},
		"unconfirmed": {func(p *txbuilder.BatchParams) {
			u := good
			u.Confirmed = false
			p.RequiredFeeInputs = []provider.Utxo{u}
		}, txbuilder.ErrInvalidParams},
		"zero value": {func(p *txbuilder.BatchParams) {
			u := good
			u.Value = 0
			p.RequiredFeeInputs = []provider.Utxo{u}
		}, txbuilder.ErrInvalidParams},
		"more than the witness allows": {func(p *txbuilder.BatchParams) {
			p.RequiredFeeInputs = testUtxos("many", wallet.MaxWitnessSignatures, 100_000)
		}, txbuilder.ErrInvalidParams},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p := payoutParams(t)
			p.RequiredFeeInputs = []provider.Utxo{good}
			tc.mutate(&p)

			_, err := txbuilder.BuildBatch(p)
			require.ErrorIs(t, err, tc.want)
		})
	}
}

func consolidationParams(t *testing.T) txbuilder.BatchParams {
	t.Helper()

	p := payoutParams(t)
	p.Receivers, p.FeeReceivers = nil, nil
	p.BridgingUtxos = []provider.Utxo{
		testUtxo("c1", 0, 50_000), testUtxo("c2", 0, 70_000), testUtxo("c3", 0, 30_000), testUtxo("c4", 0, 60_000),
	}

	return p
}

// AD-1273: a consolidation merges the largest bridging UTXOs into one coin, pays the fee from the
// fee inputs only, spends the required fee input, and takes a larger top-up when it must.
func TestBuildConsolidation(t *testing.T) {
	t.Parallel()

	p := consolidationParams(t)
	p.RequiredFeeInputs = []provider.Utxo{testUtxo("fee-change", 1, 1_000)}
	p.FeeUtxos = []provider.Utxo{testUtxo("top-up", 0, 1_000_000)}

	batch, err := txbuilder.BuildConsolidation(p, 2)
	require.NoError(t, err)
	require.NoError(t, batch.Validate())

	// the two largest, 70,000 + 60,000, to one bridging output; both fee inputs are spent
	require.Equal(t, int64(130_000), batch.Tx.TxOut[0].Value)
	require.Equal(t, p.Bridge.PkScript(), batch.Tx.TxOut[0].PkScript)
	require.Len(t, batch.Tx.TxIn, 4)
	require.ElementsMatch(t, []wire.OutPoint{p.RequiredFeeInputs[0].OutPoint, p.FeeUtxos[0].OutPoint}, feeInputsOf(batch))
	require.True(t, spends(batch.Cancel, p.RequiredFeeInputs[0].OutPoint), "cancel spends the required input")
	require.Equal(t, txbuilder.BatchTagScript(p.BatchID), batch.Tx.TxOut[len(batch.Tx.TxOut)-1].PkScript)

	// the bridging side loses nothing: the fee comes from the fee inputs
	require.Equal(t, int64(130_000), batch.Amounts[0]+batch.Amounts[1])

	// deterministic
	q := p
	q.BridgingUtxos = shuffled(3, p.BridgingUtxos)
	again, err := txbuilder.BuildConsolidation(q, 2)
	require.NoError(t, err)
	require.Equal(t, encoded(t, batch), encoded(t, again))

	// the fee is the one BuildBatch charges for the same size
	fee, _, err := txbuilder.Fees(batch)
	require.NoError(t, err)
	require.Positive(t, fee)

	// without a cap more inputs are merged
	all, err := txbuilder.BuildConsolidation(p, 0)
	require.NoError(t, err)
	require.Equal(t, int64(210_000), all.Tx.TxOut[0].Value)
}

func TestBuildConsolidationErrors(t *testing.T) {
	t.Parallel()

	p := consolidationParams(t)
	p.BridgingUtxos = p.BridgingUtxos[:1]

	_, err := txbuilder.BuildConsolidation(p, 0)
	require.ErrorIs(t, err, txbuilder.ErrNothingToConsolidate)

	p = consolidationParams(t)
	p.FeeUtxos = []provider.Utxo{testUtxo("tiny", 0, 500)}

	_, err = txbuilder.BuildConsolidation(p, 0)
	require.ErrorIs(t, err, txbuilder.ErrFeePoolInsufficient)

	p.FeeUtxos = nil

	_, err = txbuilder.BuildConsolidation(p, 0)
	require.ErrorIs(t, err, txbuilder.ErrFeePoolInsufficient)
}

// AD-1273: the required fee inputs take their share of the 10,000 vB TRUC budget, so fewer bridging
// inputs fit: a payout that needs every bridging input the limit allows with one fee input does
// not fit with five required ones, and the error says so instead of building an oversized batch.
func TestRequiredFeeInputsShrinkTheBridgingInputLimit(t *testing.T) {
	t.Parallel()

	p := payoutParams(t)
	p.Receivers = []txbuilder.Receiver{{PkScript: p2tr(0xbb), Amount: 100_000}}
	p.FeeReceivers = nil
	p.BridgingUtxos = testUtxos("many", 300, 10_000)
	p.FeeUtxos = []provider.Utxo{testUtxo("fee", 0, 5_000_000)}

	// the most bridging inputs one fee input leaves room for
	var limit int

	for k := 1; k <= 300; k++ {
		p.Receivers[0].Amount = int64(k)*10_000 - 1_000
		if _, err := txbuilder.BuildBatch(p); err != nil {
			break
		}

		limit = k
	}

	require.Greater(t, limit, 10)

	p.Receivers[0].Amount = int64(limit)*10_000 - 1_000
	mustBuild(t, p) // fits with one fee input

	p.FeeUtxos = nil
	p.RequiredFeeInputs = testUtxos("req", 5, 1_000_000)

	_, err := txbuilder.BuildBatch(p)
	require.ErrorIs(t, err, txbuilder.ErrTooManyInputs, "five fee inputs leave room for fewer bridging inputs")
}

// AD-1273: a receiver set that fills the TRUC budget with one fee input, a required input too small to
// pay and a top-up that joins it: the second fee input takes part of the budget the receivers were
// admitted with. The result is a valid batch (at most 10,000 vB) or a clean ErrTooManyOutputs, never an
// oversized batch or another error.
func TestRequiredFeeInputsWithANearBudgetReceiverSet(t *testing.T) {
	t.Parallel()

	_, bridge, fee := testValidators(t, 4)
	budget := txbuilder.ReceiverOutputBudget(bridge, fee)

	for _, n := range []int{budget/43 - 3, budget/43 - 2, budget/43 - 1, budget / 43} {
		p := payoutParams(t)
		p.FeeReceivers = nil
		p.Receivers = nil

		for i := range n {
			p.Receivers = append(p.Receivers, txbuilder.Receiver{PkScript: p2tr(byte(i + 1)), Amount: 1_000})
		}

		p.BridgingUtxos = []provider.Utxo{testUtxo("big", 0, 10_000_000)}
		p.RequiredFeeInputs = []provider.Utxo{testUtxo("fee-change", 1, 1_000)}
		p.FeeUtxos = []provider.Utxo{testUtxo("top-up", 0, 5_000_000)}

		batch, err := txbuilder.BuildBatch(p)
		if err != nil {
			require.ErrorIs(t, err, txbuilder.ErrTooManyOutputs, "%d receivers", n)

			continue
		}

		require.NoError(t, batch.Validate(), "%d receivers", n)

		vsize, _, err := batch.SignedVSize()
		require.NoError(t, err)
		require.LessOrEqual(t, vsize, 10_000, "%d receivers", n)
		require.Len(t, feeInputsOf(batch), 2, "%d receivers", n)
	}
}
