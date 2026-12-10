package txbuilder_test

import (
	"testing"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
)

// relayerInput is a confirmed relayer UTXO locked by a P2TR key-path script.
func relayerInput(label string, value int64) txbuilder.Input {
	return txbuilder.Input{Utxo: testUtxo(label, 1, value), PkScript: p2tr(0x77)}
}

// smallBatch is the batch of the measured boost table: 1 bridging input, 1 P2TR receiver, 1
// sat/vB, 443 vB, 443 sat of fee.
func smallBatch(t *testing.T) *wallet.Batch {
	t.Helper()

	_, bridge, fee := testValidators(t, 4)

	return mustBuild(t, txbuilder.BatchParams{
		BatchID: 3, Height: 100, SigningHeight: 100,
		BaseFeeRate: 1_000, BatchFeeMultiplierPct: 100, IncrementalRelayFee: 100,
		Receivers:     []txbuilder.Receiver{{PkScript: p2tr(0xbb), Amount: 60_000}},
		BridgingUtxos: testUtxos("bridge", 1, 100_000),
		FeeUtxos:      testUtxos("fee", 1, 1_000_000),
		Bridge:        bridge, Fee: fee,
	})
}

func TestBatchParentAndCancelParent(t *testing.T) {
	t.Parallel()

	batch := smallBatch(t)

	parent, err := txbuilder.BatchParent(batch)
	require.NoError(t, err)
	require.Same(t, batch.Tx, parent.Tx)
	require.Equal(t, 443, parent.VSize)
	require.Equal(t, int64(443), parent.Fee)

	cancel, err := txbuilder.CancelParent(batch)
	require.NoError(t, err)
	require.Same(t, batch.Cancel, cancel.Tx)
	require.Equal(t, 223, cancel.VSize)
	require.Equal(t, int64(466), cancel.Fee)

	bare := *batch
	bare.Cancel = nil

	_, err = txbuilder.CancelParent(&bare)
	require.ErrorIs(t, err, txbuilder.ErrInvalidParams)

	_, err = txbuilder.CancelParent(nil)
	require.ErrorIs(t, err, txbuilder.ErrInvalidParams)

	_, err = txbuilder.BatchParent(&wallet.Batch{})
	require.Error(t, err)

	broken := *batch
	broken.Cancel = nil
	broken.Tx = batch.Tx.Copy()
	broken.Tx.TxOut[0].Value += 10_000_000_000

	_, err = txbuilder.BatchParent(&broken)
	require.Error(t, err)

	_, err = txbuilder.CancelParent(&wallet.Batch{Cancel: wire.NewMsgTx(3)})
	require.Error(t, err)
}

// TestBuildChildMatchesTheMeasuredBoost: the measured boost of a 443 vB batch at 6,038 sat/kvB
// is a 153 vB child that pays 3,156 sat.
func TestBuildChildMatchesTheMeasuredBoost(t *testing.T) {
	t.Parallel()

	batch := smallBatch(t)

	parent, err := txbuilder.BatchParent(batch)
	require.NoError(t, err)

	input := relayerInput("relayer", 1_000_000)

	child, err := txbuilder.BuildChild(txbuilder.ChildParams{
		Parent: *parent, MaxFee: testMaxFee, TargetFeeRate: 6_038, Candidates: []txbuilder.Input{input}, ChangeScript: p2tr(0x88),
	})
	require.NoError(t, err)

	require.Equal(t, 153, child.VSize)
	require.Equal(t, int64(3_156), child.Fee)

	// the package reaches the target
	require.GreaterOrEqual(t, (parent.Fee+child.Fee)*1_000, int64(6_038)*int64(parent.VSize+child.VSize))

	tx := child.Tx
	require.Equal(t, int32(3), tx.Version)
	require.Zero(t, tx.LockTime)
	require.Len(t, tx.TxIn, 2)

	// the anchor first, then the relayer UTXO
	require.Equal(t, wire.OutPoint{Hash: parent.Tx.TxHash(), Index: child.AnchorIndex}, tx.TxIn[0].PreviousOutPoint)
	require.Equal(t, input.Utxo.OutPoint, tx.TxIn[1].PreviousOutPoint)
	require.Equal(t, txbuilder.AnchorScript(), parent.Tx.TxOut[child.AnchorIndex].PkScript)

	for _, in := range tx.TxIn {
		require.Equal(t, uint32(0xfffffffd), in.Sequence)
		require.Empty(t, in.Witness)
		require.Empty(t, in.SignatureScript)
	}

	// one change output: the anchor and the UTXO, less the fee
	require.Len(t, tx.TxOut, 1)
	require.Equal(t, p2tr(0x88), tx.TxOut[0].PkScript)
	require.Equal(t, int64(240+1_000_000-3_156), tx.TxOut[0].Value)

	// the prevouts for signing, in input order
	require.Len(t, child.Prevouts, 2)
	require.Equal(t, int64(240), child.Prevouts[0].Value)
	require.Equal(t, txbuilder.AnchorScript(), child.Prevouts[0].PkScript)
	require.Equal(t, input.Utxo.Value, child.Prevouts[1].Value)
	require.Equal(t, input.PkScript, child.Prevouts[1].PkScript)

	// the child does not change the parent's identity: it is a separate transaction
	require.NotEqual(t, parent.Tx.TxHash(), tx.TxHash())
}

func TestBuildChildFeeTerms(t *testing.T) {
	t.Parallel()

	batch := smallBatch(t)

	parent, err := txbuilder.BatchParent(batch)
	require.NoError(t, err)

	build := func(mutate func(p *txbuilder.ChildParams)) *txbuilder.Child {
		p := txbuilder.ChildParams{
			Parent: *parent, MaxFee: testMaxFee, TargetFeeRate: 1_000, ChangeScript: p2tr(0x88),
			Candidates: []txbuilder.Input{relayerInput("relayer", 10_000_000)},
		}
		mutate(&p)

		child, err := txbuilder.BuildChild(p)
		require.NoError(t, err)

		return child
	}

	// the target feerate is below what the parent already pays: the child pays only its own
	// relay fee (1,000 sat/kvB x 153 vB)
	require.Equal(t, int64(153), build(func(p *txbuilder.ChildParams) { p.TargetFeeRate = 500 }).Fee)

	// package term: ceil(rate x (443 + 153)) - 443
	require.Equal(t, int64(20_000*596/1_000-443), build(func(p *txbuilder.ChildParams) { p.TargetFeeRate = 20_000 }).Fee)

	// a rate that is not a whole number of satoshis rounds up: 1,234 sat/kvB x 596 vB = 735.4
	require.Equal(t, int64(736-443), build(func(p *txbuilder.ChildParams) { p.TargetFeeRate = 1_234 }).Fee)

	// sibling eviction: pay the sibling's fee and the incremental fee of the child's own size
	// (1,000 sat/kvB x 153 vB = 153 sat)
	require.Equal(t, int64(986+153), build(func(p *txbuilder.ChildParams) { p.SiblingFee = 986 }).Fee)
	require.Equal(t, int64(986+16), build(func(p *txbuilder.ChildParams) {
		p.SiblingFee, p.IncrementalRelayFee = 986, 100
	}).Fee)

	// a sibling that is cheap does not lower the package term
	require.Equal(t, int64(20_000*596/1_000-443), build(func(p *txbuilder.ChildParams) {
		p.TargetFeeRate, p.SiblingFee = 20_000, 10
	}).Fee)

	// replacement of other transactions by the package: their fees and the incremental fee of
	// the whole package, less what the parent already pays
	require.Equal(t, int64(835+60-443), build(func(p *txbuilder.ChildParams) {
		p.ReplacedFee, p.IncrementalRelayFee = 835, 100
	}).Fee) // 100 x 596 / 1,000 = 59.6 -> 60

	// the largest of the terms wins
	require.Equal(t, int64(50_000), build(func(p *txbuilder.ChildParams) {
		p.TargetFeeRate, p.ReplacedFee, p.SiblingFee = 20_000, 50_443-60, 100
		p.IncrementalRelayFee = 100
	}).Fee)

	// a custom minimum relay fee
	require.Equal(t, int64(2*153), build(func(p *txbuilder.ChildParams) { p.TargetFeeRate, p.MinRelayFee = 1, 2_000 }).Fee)
}

func TestBuildChildCoinSelection(t *testing.T) {
	t.Parallel()

	batch := smallBatch(t)

	parent, err := txbuilder.BatchParent(batch)
	require.NoError(t, err)

	small := relayerInput("small", 2_000)
	mid := relayerInput("mid", 5_000)
	big := relayerInput("big", 50_000)

	build := func(target int64, in ...txbuilder.Input) (*txbuilder.Child, error) {
		return txbuilder.BuildChild(txbuilder.ChildParams{
			Parent: *parent, MaxFee: testMaxFee, TargetFeeRate: target, Candidates: in, ChangeScript: p2tr(0x88),
		})
	}

	// the largest UTXO first, and no more than needed
	child, err := build(10_000, small, big, mid)
	require.NoError(t, err)
	require.Len(t, child.Tx.TxIn, 2)
	require.Equal(t, big.Utxo.OutPoint, child.Tx.TxIn[1].PreviousOutPoint)

	// a boost that the largest UTXO cannot pay alone takes the next as well (fee ~ 25,000)
	child, err = build(40_000, small, mid, relayerInput("mid2", 20_000), relayerInput("mid3", 20_000))
	require.NoError(t, err)
	require.Len(t, child.Tx.TxIn, 3)

	// the order of the candidates does not matter
	again, err := build(40_000, relayerInput("mid3", 20_000), mid, relayerInput("mid2", 20_000), small)
	require.NoError(t, err)
	require.Equal(t, child.Tx.TxHash(), again.Tx.TxHash())

	// equal values: the outpoint breaks the tie
	a, b := relayerInput("tie-a", 30_000), relayerInput("tie-b", 30_000)
	first, err := build(10_000, a, b)
	require.NoError(t, err)

	second, err := build(10_000, b, a)
	require.NoError(t, err)
	require.Equal(t, first.Tx.TxHash(), second.Tx.TxHash())

	// not enough
	_, err = build(100_000, small, mid)
	require.ErrorIs(t, err, txbuilder.ErrInsufficientFunds)

	_, err = build(10_000)
	require.ErrorIs(t, err, txbuilder.ErrInsufficientFunds)

	// a change below dust is not an output: at 10 sat/vB the boost pays 10 x 596 - 443 = 5,517
	// sat, and a UTXO of 5,377 sat would leave 240 + 5,377 - 5,517 = 100 sat of change
	_, err = build(10_000, relayerInput("edge", 5_377))
	require.ErrorIs(t, err, txbuilder.ErrInsufficientFunds)

	// duplicates are a caller bug
	_, err = build(1_000, big, big)
	require.ErrorIs(t, err, txbuilder.ErrDuplicateUtxo)
}

func TestBuildChildSkipsUnconfirmedUtxos(t *testing.T) {
	t.Parallel()

	parent, err := txbuilder.BatchParent(smallBatch(t))
	require.NoError(t, err)

	unconfirmed := relayerInput("pending", 1_000_000)
	unconfirmed.Utxo.Confirmed = false

	p := txbuilder.ChildParams{
		Parent: *parent, MaxFee: testMaxFee, TargetFeeRate: 2_000, Candidates: []txbuilder.Input{unconfirmed}, ChangeScript: p2tr(0x88),
	}

	// a TRUC child may have only the batch as unconfirmed ancestor
	_, err = txbuilder.BuildChild(p)
	require.ErrorIs(t, err, txbuilder.ErrInsufficientFunds)

	p.Candidates = append(p.Candidates, relayerInput("confirmed", 100_000))

	child, err := txbuilder.BuildChild(p)
	require.NoError(t, err)
	require.Len(t, child.Tx.TxIn, 2)
	require.Equal(t, relayerInput("confirmed", 0).Utxo.OutPoint, child.Tx.TxIn[1].PreviousOutPoint)
}

func TestBuildChildStaysWithinTheTRUCChildSize(t *testing.T) {
	t.Parallel()

	parent, err := txbuilder.BatchParent(smallBatch(t))
	require.NoError(t, err)

	p2pkhInput := func(i int) txbuilder.Input {
		return txbuilder.Input{Utxo: testUtxo("legacy", uint32(i), 5_000), PkScript: p2pkh(0x66)}
	}

	candidates := make([]txbuilder.Input, 0, 12)

	for i := range 12 {
		candidates = append(candidates, p2pkhInput(i))
	}

	// 6 inputs of 148 vB fit under 1,000 vB but hold too little for a 100 sat/vB boost; the 7th
	// would make the child too large
	_, err = txbuilder.BuildChild(txbuilder.ChildParams{
		Parent: *parent, MaxFee: testMaxFee, TargetFeeRate: 100_000, Candidates: candidates, ChangeScript: p2tr(0x88),
	})
	require.ErrorIs(t, err, txbuilder.ErrTooLarge)

	// at 20 sat/vB the boost needs all 6 inputs (5 leave 123 sat of change), 983 vB, below the limit
	child, err := txbuilder.BuildChild(txbuilder.ChildParams{
		Parent: *parent, MaxFee: testMaxFee, TargetFeeRate: 20_000, Candidates: candidates, ChangeScript: p2tr(0x88),
	})
	require.NoError(t, err)
	require.LessOrEqual(t, child.VSize, txbuilder.MaxChildVSize)
	require.Len(t, child.Tx.TxIn, 7)
	require.Equal(t, 983, child.VSize)
}

func TestBuildChildRejectsInvalidInput(t *testing.T) {
	t.Parallel()

	batch := smallBatch(t)

	parent, err := txbuilder.BatchParent(batch)
	require.NoError(t, err)

	good := txbuilder.ChildParams{
		Parent: *parent, MaxFee: testMaxFee, TargetFeeRate: 2_000, ChangeScript: p2tr(0x88),
		Candidates: []txbuilder.Input{relayerInput("relayer", 1_000_000)},
	}

	_, err = txbuilder.BuildChild(good)
	require.NoError(t, err)

	noAnchor := batch.Tx.Copy()
	noAnchor.TxOut = noAnchor.TxOut[:len(noAnchor.TxOut)-3]

	v2 := batch.Tx.Copy()
	v2.Version = 2

	for _, tc := range []struct {
		name   string
		mutate func(p *txbuilder.ChildParams)
		err    error
	}{
		{"no parent", func(p *txbuilder.ChildParams) { p.Parent.Tx = nil }, txbuilder.ErrInvalidParams},
		{"parent without outputs", func(p *txbuilder.ChildParams) { p.Parent.Tx = wire.NewMsgTx(3) }, txbuilder.ErrInvalidParams},
		{"parent is not TRUC", func(p *txbuilder.ChildParams) { p.Parent.Tx = v2 }, txbuilder.ErrInvalidParams},
		{"parent without anchor", func(p *txbuilder.ChildParams) { p.Parent.Tx = noAnchor }, txbuilder.ErrNoAnchor},
		{"parent size zero", func(p *txbuilder.ChildParams) { p.Parent.VSize = 0 }, txbuilder.ErrInvalidParams},
		{"parent size above TRUC", func(p *txbuilder.ChildParams) { p.Parent.VSize = 10_001 }, txbuilder.ErrInvalidParams},
		{"negative parent fee", func(p *txbuilder.ChildParams) { p.Parent.Fee = -1 }, txbuilder.ErrInvalidParams},
		{"zero target", func(p *txbuilder.ChildParams) { p.TargetFeeRate = 0 }, txbuilder.ErrInvalidParams},
		{"target above the maximum", func(p *txbuilder.ChildParams) { p.TargetFeeRate = txbuilder.MaxBaseFeeRate + 1 }, txbuilder.ErrInvalidParams},
		{"negative incremental fee", func(p *txbuilder.ChildParams) { p.IncrementalRelayFee = -1 }, txbuilder.ErrInvalidParams},
		{"negative minimum fee", func(p *txbuilder.ChildParams) { p.MinRelayFee = -1 }, txbuilder.ErrInvalidParams},
		{"negative sibling fee", func(p *txbuilder.ChildParams) { p.SiblingFee = -1 }, txbuilder.ErrInvalidParams},
		{"negative replaced fee", func(p *txbuilder.ChildParams) { p.ReplacedFee = -1 }, txbuilder.ErrInvalidParams},
		{"non-standard change script", func(p *txbuilder.ChildParams) { p.ChangeScript = []byte{0x6a, 0x01, 0x01} }, txbuilder.ErrNonStandardScript},
		{"no change script", func(p *txbuilder.ChildParams) { p.ChangeScript = nil }, txbuilder.ErrNonStandardScript},
		{"unsupported relayer script", func(p *txbuilder.ChildParams) {
			p.Candidates = []txbuilder.Input{{Utxo: testUtxo("odd", 0, 1_000_000), PkScript: []byte{0x51}}}
		}, txbuilder.ErrUnsupportedScript},
		{"relayer value above the supply", func(p *txbuilder.ChildParams) {
			p.Candidates = []txbuilder.Input{{Utxo: provider.Utxo{
				OutPoint: testUtxo("rich", 0, 0).OutPoint, Value: 2_100_000_000_000_001, Confirmed: true,
			}, PkScript: p2tr(1)}}
		}, txbuilder.ErrInvalidParams},
	} {
		p := good
		tc.mutate(&p)

		_, err := txbuilder.BuildChild(p)
		require.ErrorIs(t, err, tc.err, tc.name)
	}
}

func TestBuildChildSpendsTheCancelAnchor(t *testing.T) {
	t.Parallel()

	batch := smallBatch(t)

	parent, err := txbuilder.CancelParent(batch)
	require.NoError(t, err)

	child, err := txbuilder.BuildChild(txbuilder.ChildParams{
		Parent: *parent, MaxFee: testMaxFee, TargetFeeRate: 7_000, ChangeScript: p2tr(0x88),
		Candidates: []txbuilder.Input{relayerInput("relayer", 1_000_000)},
		// cancel_b replaces b: its fee and the incremental fee of the package
		ReplacedFee: 443, IncrementalRelayFee: 100,
	})
	require.NoError(t, err)

	require.Equal(t, wire.OutPoint{Hash: batch.Cancel.TxHash(), Index: 1}, child.Tx.TxIn[0].PreviousOutPoint)
	require.Equal(t, uint32(1), child.AnchorIndex)

	// the package pays the target feerate
	require.GreaterOrEqual(t, (parent.Fee+child.Fee)*1_000, int64(7_000)*int64(parent.VSize+child.VSize))
}

func TestNewPackage(t *testing.T) {
	t.Parallel()

	batch := smallBatch(t)

	parent, err := txbuilder.BatchParent(batch)
	require.NoError(t, err)

	child, err := txbuilder.BuildChild(txbuilder.ChildParams{
		Parent: *parent, MaxFee: testMaxFee, TargetFeeRate: 5_000, ChangeScript: p2tr(0x88),
		Candidates: []txbuilder.Input{relayerInput("relayer", 1_000_000)},
	})
	require.NoError(t, err)

	pkg, err := txbuilder.NewPackage(batch.Tx, child.Tx)
	require.NoError(t, err)
	require.Equal(t, []*wire.MsgTx{batch.Tx, child.Tx}, pkg.Txs(), "parent first")

	// the child spends the parent's anchor: not the cancel's
	_, err = txbuilder.NewPackage(batch.Cancel, child.Tx)
	require.ErrorIs(t, err, txbuilder.ErrNoAnchor)

	// a child that spends another output of the parent than the anchor
	other := child.Tx.Copy()
	other.TxIn[0].PreviousOutPoint.Index = 0

	_, err = txbuilder.NewPackage(batch.Tx, other)
	require.ErrorIs(t, err, txbuilder.ErrNoAnchor)

	// an index past the parent's outputs
	past := child.Tx.Copy()
	past.TxIn[0].PreviousOutPoint.Index = 99

	_, err = txbuilder.NewPackage(batch.Tx, past)
	require.ErrorIs(t, err, txbuilder.ErrNoAnchor)

	// not TRUC
	v2 := child.Tx.Copy()
	v2.Version = 2

	_, err = txbuilder.NewPackage(batch.Tx, v2)
	require.ErrorIs(t, err, txbuilder.ErrInvalidParams)

	v2parent := batch.Tx.Copy()
	v2parent.Version = 2

	_, err = txbuilder.NewPackage(v2parent, child.Tx)
	require.ErrorIs(t, err, txbuilder.ErrInvalidParams)

	_, err = txbuilder.NewPackage(nil, child.Tx)
	require.ErrorIs(t, err, txbuilder.ErrInvalidParams)

	_, err = txbuilder.NewPackage(batch.Tx, nil)
	require.ErrorIs(t, err, txbuilder.ErrInvalidParams)
}
