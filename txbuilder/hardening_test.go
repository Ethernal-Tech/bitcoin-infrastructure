package txbuilder_test

import (
	"testing"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
)

// TestBuildBatchNeverPaysLessThanTheMinimumRelayFee: at a base rate whose batch rate is under
// 1 sat/vB the fee is the relay floor, so a node accepts the transaction.
func TestBuildBatchNeverPaysLessThanTheMinimumRelayFee(t *testing.T) {
	t.Parallel()

	p := payoutParams(t)
	p.BaseFeeRate = 500 // 0.5 sat/vB x 1.20 = 0.6 sat/vB
	p.FeeUtxos = testUtxos("fee", 1, 10_000_000)

	batch := mustBuild(t, p)

	vsize, cancelVSize, err := batch.SignedVSize()
	require.NoError(t, err)

	fee, cancelFee, err := txbuilder.Fees(batch)
	require.NoError(t, err)
	require.Equal(t, int64(vsize), fee, "exactly 1 sat/vB")
	require.GreaterOrEqual(t, cancelFee, int64(cancelVSize))

	// a configured floor
	p.MinRelayFee = 3_000
	batch = mustBuild(t, p)

	fee, _, err = txbuilder.Fees(batch)
	require.NoError(t, err)
	require.Equal(t, int64(3*vsize), fee)

	// the floor of the cancel alone, when the replacement floor is lower
	cancel, err := txbuilder.BuildCancel(batch, txbuilder.CancelParams{
		BatchID: 1, SigningHeight: p.SigningHeight, BaseFeeRate: 1, MinRelayFee: 20_000, IncrementalRelayFee: 1,
	})
	require.NoError(t, err)
	require.Equal(t, int64(20*cancelVSize), 10_000_000-sumValues(cancel.TxOut))

	_, err = txbuilder.BuildCancel(batch, txbuilder.CancelParams{BatchID: 1, BaseFeeRate: 1, MinRelayFee: -1})
	require.ErrorIs(t, err, txbuilder.ErrInvalidParams)

	p.MinRelayFee = txbuilder.MaxBaseFeeRate + 1
	_, err = txbuilder.BuildBatch(p)
	require.ErrorIs(t, err, txbuilder.ErrInvalidParams)
}

func TestBuildBatchRefusesUnconfirmedUtxos(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		mutate func(p *txbuilder.BatchParams)
	}{
		{"bridging", func(p *txbuilder.BatchParams) { p.BridgingUtxos[0].Confirmed = false }},
		{"fee", func(p *txbuilder.BatchParams) { p.FeeUtxos[0].Confirmed = false }},
		{"reserved", func(p *txbuilder.BatchParams) {
			u := testUtxo("refund", 0, 100_000)
			u.Confirmed = false
			p.ReservedBridgingInputs = []provider.Utxo{u}
		}},
	} {
		p := payoutParams(t)
		tc.mutate(&p)

		_, err := txbuilder.BuildBatch(p)
		require.ErrorIs(t, err, txbuilder.ErrInvalidParams, tc.name)
	}
}

func TestValidateOutputRefusesTheAnchor(t *testing.T) {
	t.Parallel()

	err := txbuilder.ValidateOutput(txbuilder.AnchorScript(), 1_000_000)
	require.ErrorIs(t, err, txbuilder.ErrNonStandardScript)

	// the batch refuses a receiver that is an anchor
	p := payoutParams(t)
	p.Receivers = append(p.Receivers, txbuilder.Receiver{PkScript: txbuilder.AnchorScript(), Amount: 1_000})

	_, err = txbuilder.BuildBatch(p)
	require.ErrorIs(t, err, txbuilder.ErrNonStandardScript)
}

func TestBuildBatchRefusesReceiversThatAreTheBridgeOrFeeAddress(t *testing.T) {
	t.Parallel()

	p := payoutParams(t)

	for _, script := range [][]byte{p.Bridge.PkScript(), p.Fee.PkScript()} {
		q := p
		q.Receivers = []txbuilder.Receiver{{PkScript: script, Amount: 10_000}, {PkScript: p2tr(0xbb), Amount: 10_000}}

		_, err := txbuilder.BuildBatch(q)
		require.ErrorIs(t, err, txbuilder.ErrInvalidParams)
	}
}

// withExtraAnchor returns a copy of the parent with a P2A output before every other output, as
// a receiver of a (hand-made) transaction could have.
func withExtraAnchor(parent *txbuilder.Parent) *txbuilder.Parent {
	tx := parent.Tx.Copy()
	tx.TxOut = append([]*wire.TxOut{wire.NewTxOut(240, txbuilder.AnchorScript())}, tx.TxOut...)

	return &txbuilder.Parent{Tx: tx, Fee: parent.Fee, VSize: parent.VSize}
}

func TestBoostSpendsTheLastAnchor(t *testing.T) {
	t.Parallel()

	parent, err := txbuilder.BatchParent(smallBatch(t))
	require.NoError(t, err)

	tricky := withExtraAnchor(parent)
	last := uint32(len(tricky.Tx.TxOut) - 2) // anchor, tag

	require.Equal(t, txbuilder.AnchorScript(), tricky.Tx.TxOut[0].PkScript)
	require.Equal(t, txbuilder.AnchorScript(), tricky.Tx.TxOut[last].PkScript)

	child, err := txbuilder.BuildChild(txbuilder.ChildParams{
		Parent: *tricky, MaxFee: testMaxFee, TargetFeeRate: 5_000, ChangeScript: p2tr(0x88),
		Candidates: []txbuilder.Input{relayerInput("relayer", 1_000_000)},
	})
	require.NoError(t, err)
	require.Equal(t, last, child.AnchorIndex, "the protocol anchor precedes the tag, the first P2A is not it")
	require.Equal(t, last, child.Tx.TxIn[0].PreviousOutPoint.Index)

	_, err = txbuilder.NewPackage(tricky.Tx, child.Tx)
	require.NoError(t, err)

	// a child of the first P2A is not the protocol's boost
	other := child.Tx.Copy()
	other.TxIn[0].PreviousOutPoint.Index = 0

	_, err = txbuilder.NewPackage(tricky.Tx, other)
	require.ErrorIs(t, err, txbuilder.ErrNoAnchor)
}

func TestReceiverOutputBudget(t *testing.T) {
	t.Parallel()

	_, bridge, fee := testValidators(t, 4)

	// 10,000 - 11 - 2 x 43 - 36 = 9,867 vB, less one bridging and one fee input of 133.5 vB
	budget := txbuilder.ReceiverOutputBudget(bridge, fee)
	require.Equal(t, 9_600, budget)
	require.Equal(t, 223, budget/43)

	build := func(receivers int) error {
		p := payoutParams(t)
		p.FeeReceivers = nil
		p.Receivers = nil
		p.BridgingUtxos = testUtxos("bridge", 1, 10_000_000)
		p.FeeUtxos = testUtxos("fee", 1, 50_000_000)

		for i := range receivers {
			script := p2tr(0x01)
			script[2], script[3] = byte(i), byte(i>>8)

			p.Receivers = append(p.Receivers, txbuilder.Receiver{PkScript: script, Amount: 1_000})
		}

		_, err := txbuilder.BuildBatch(p)

		return err
	}

	require.NoError(t, build(budget/43), "the largest set the budget allows fits, with one input of each kind")
	require.ErrorIs(t, build(budget/43+1), txbuilder.ErrTooManyOutputs)
}

func TestBuildChildMaxFee(t *testing.T) {
	t.Parallel()

	parent, err := txbuilder.BatchParent(smallBatch(t))
	require.NoError(t, err)

	p := txbuilder.ChildParams{
		Parent: *parent, TargetFeeRate: 6_038, ChangeScript: p2tr(0x88),
		Candidates: []txbuilder.Input{relayerInput("relayer", 1_000_000)}, MaxFee: 3_156,
	}

	child, err := txbuilder.BuildChild(p)
	require.NoError(t, err)
	require.Equal(t, int64(3_156), child.Fee, "a fee equal to the cap is allowed")

	p.MaxFee = 3_155

	_, err = txbuilder.BuildChild(p)
	require.ErrorIs(t, err, txbuilder.ErrFeeTooHigh)

	for _, limit := range []int64{0, -1} {
		p.MaxFee = limit

		_, err = txbuilder.BuildChild(p)
		require.ErrorIs(t, err, txbuilder.ErrInvalidParams, "the cap is required")
	}
}

func TestBuildChildRefusesTheSameOutpointWithDifferentValues(t *testing.T) {
	t.Parallel()

	parent, err := txbuilder.BatchParent(smallBatch(t))
	require.NoError(t, err)

	a := relayerInput("relayer", 1_000_000)
	b := a
	b.Utxo.Value = 900_000

	_, err = txbuilder.BuildChild(txbuilder.ChildParams{
		Parent: *parent, MaxFee: testMaxFee, TargetFeeRate: 5_000, ChangeScript: p2tr(0x88),
		Candidates: []txbuilder.Input{a, b},
	})
	require.ErrorIs(t, err, txbuilder.ErrDuplicateUtxo)
}

func TestBuildBatchRefusesAReferenceHeightAboveTheSigningHeight(t *testing.T) {
	t.Parallel()

	p := payoutParams(t)
	p.Height = p.SigningHeight + 1

	_, err := txbuilder.BuildBatch(p)
	require.ErrorIs(t, err, txbuilder.ErrInvalidParams)

	// equal heights are fine: cancel_b is final CancelAfterBlocks later
	p.Height = p.SigningHeight

	batch := mustBuild(t, p)
	require.Greater(t, batch.Cancel.LockTime, batch.Tx.LockTime)
}

func TestCancelAndFeesRefuseMalformedBatches(t *testing.T) {
	t.Parallel()

	batch := mustBuild(t, payoutParams(t))
	cp := txbuilder.CancelParams{BatchID: 1, SigningHeight: 880_002, BaseFeeRate: 1_000}

	short := *batch
	short.Groups = batch.Groups[:1]

	noScripts := *batch
	noScripts.Bridge = nil

	for name, bad := range map[string]*wallet.Batch{"short groups": &short, "no scripts": &noScripts} {
		_, err := txbuilder.BuildCancel(bad, cp)
		require.ErrorIs(t, err, txbuilder.ErrInvalidParams, name)

		_, _, err = txbuilder.Fees(bad)
		require.ErrorIs(t, err, txbuilder.ErrInvalidParams, name)

		_, err = txbuilder.BatchParent(bad)
		require.Error(t, err, name)
	}
}

func TestBuildBatchPaddingIsBestEffort(t *testing.T) {
	t.Parallel()

	rich := payoutParams(t)
	rich.BridgingUtxos = testUtxos("bridge", 10, 90_000)
	rich.FeeUtxos = testUtxos("fee", 1, 10_000_000)

	_, cancelFee, err := txbuilder.Fees(mustBuild(t, rich))
	require.NoError(t, err)

	// a fee UTXO that pays the plain batch and its cancel, but not the larger padded pair
	p := rich
	p.FeeUtxos = testUtxos("fee", 1, cancelFee+240+330)

	plain := mustBuild(t, p)

	p.MinBridgingInputs = 8

	padded, err := txbuilder.BuildBatch(p)
	require.NoError(t, err)
	require.Equal(t, encoded(t, plain), encoded(t, padded), "built without the padding")

	// with room in the fee pool the padding is used
	p.FeeUtxos = rich.FeeUtxos
	require.Len(t, mustBuild(t, p).Tx.TxIn, 9)

	// other errors are not retried
	p.BridgingUtxos = nil
	_, err = txbuilder.BuildBatch(p)
	require.ErrorIs(t, err, txbuilder.ErrInsufficientFunds)
}

func TestReplacedFee(t *testing.T) {
	t.Parallel()

	total, err := txbuilder.ReplacedFee(443, 392, 986)
	require.NoError(t, err)
	require.Equal(t, int64(1_821), total)

	total, err = txbuilder.ReplacedFee()
	require.NoError(t, err)
	require.Zero(t, total)

	_, err = txbuilder.ReplacedFee(1, -1)
	require.ErrorIs(t, err, txbuilder.ErrInvalidParams)

	_, err = txbuilder.ReplacedFee(2_100_000_000_000_000, 1)
	require.ErrorIs(t, err, txbuilder.ErrInvalidParams)
}
