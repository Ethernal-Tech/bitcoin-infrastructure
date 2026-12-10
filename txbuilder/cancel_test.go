package txbuilder_test

import (
	"testing"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
)

func TestBuildCancelStructure(t *testing.T) {
	t.Parallel()

	p := payoutParams(t)
	p.FeeUtxos = testUtxos("fee", 2, 400_000)
	p.MaxFeeUtxoCount = 2

	batch := mustBuild(t, p)
	cancel := batch.Cancel

	require.Equal(t, int32(3), cancel.Version)
	require.Equal(t, p.SigningHeight+6, cancel.LockTime)

	var feeInputs []wire.OutPoint

	for i, g := range batch.Groups {
		if g == wallet.GroupFee {
			feeInputs = append(feeInputs, batch.Tx.TxIn[i].PreviousOutPoint)
		}
	}

	require.Len(t, cancel.TxIn, len(feeInputs))

	for j, in := range cancel.TxIn {
		require.Equal(t, feeInputs[j], in.PreviousOutPoint, "cancel_b spends b's fee inputs, in order")
		require.Less(t, in.Sequence, uint32(0xffffffff), "locktime is enforced")
		require.Equal(t, uint32(0xfffffffd), in.Sequence)
	}

	// fee change to the fee address, the anchor, the tag
	require.Len(t, cancel.TxOut, 3)
	require.Equal(t, p.Fee.PkScript(), cancel.TxOut[0].PkScript)
	require.Equal(t, txbuilder.AnchorScript(), cancel.TxOut[1].PkScript)
	require.Equal(t, int64(240), cancel.TxOut[1].Value)

	id, ok := txbuilder.ParseCancelTag(cancel.TxOut[2].PkScript)
	require.True(t, ok)
	require.Equal(t, p.BatchID, id)
	require.Zero(t, cancel.TxOut[2].Value)

	// nothing of the bridging side is touched
	for _, in := range cancel.TxIn {
		for i, g := range batch.Groups {
			if batch.Tx.TxIn[i].PreviousOutPoint == in.PreviousOutPoint {
				require.Equal(t, wallet.GroupFee, g)
			}
		}
	}
}

// TestBuildCancelFeeMatchesTheMeasuredSizes pins the sizes and fees of the measured table: a
// batch with one bridging input and one P2TR receiver at 1 sat/vB, incremental relay fee of
// 100 sat/kvB.
func TestBuildCancelFeeMatchesTheMeasuredSizes(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		n                        int
		vsize, cancelVSize       int
		batchFee, cancelFee, tag int64
	}{
		{4, 443, 223, 443, 466, 391},
		{7, 559, 282, 559, 588, 494},
		{10, 677, 340, 677, 711, 595},
	} {
		_, bridge, fee := testValidators(t, tc.n)

		p := txbuilder.BatchParams{
			BatchID: 1, Height: 100, SigningHeight: 100,
			BaseFeeRate: 1_000, BatchFeeMultiplierPct: 100, IncrementalRelayFee: 100,
			Receivers:     []txbuilder.Receiver{{PkScript: p2tr(0xbb), Amount: 60_000}},
			BridgingUtxos: testUtxos("bridge", 1, 100_000),
			FeeUtxos:      testUtxos("fee", 1, 1_000_000),
			Bridge:        bridge, Fee: fee,
		}

		batch := mustBuild(t, p)

		vsize, cancelVSize, err := batch.SignedVSize()
		require.NoError(t, err)
		require.Equal(t, tc.vsize, vsize, "n=%d", tc.n)
		require.Equal(t, tc.cancelVSize, cancelVSize, "n=%d", tc.n)

		feeB, cancelFee, err := txbuilder.Fees(batch)
		require.NoError(t, err)
		require.Equal(t, tc.batchFee, feeB, "n=%d", tc.n)
		require.Equal(t, tc.cancelFee, cancelFee, "n=%d", tc.n)

		// the 1.75 x rate term is smaller than the replacement floor
		require.Less(t, ceilFee(cancelVSize, 1_000, 175), cancelFee)
		require.Equal(t, tc.tag, ceilFee(cancelVSize, 1_000, 175))
	}
}

func TestBuildCancelFeeIsTheLargerOfTheTwoTerms(t *testing.T) {
	t.Parallel()

	p := payoutParams(t)
	p.FeeUtxos = testUtxos("fee", 1, 50_000_000)

	batch := mustBuild(t, p)
	feeB, _, err := txbuilder.Fees(batch)
	require.NoError(t, err)

	_, cancelVSize, err := batch.SignedVSize()
	require.NoError(t, err)

	cp := txbuilder.CancelParams{BatchID: p.BatchID, SigningHeight: p.SigningHeight, BaseFeeRate: p.BaseFeeRate}

	feeOf := func(cp txbuilder.CancelParams) int64 {
		cancel, err := txbuilder.BuildCancel(batch, cp)
		require.NoError(t, err)

		return 50_000_000 - sumValues(cancel.TxOut)
	}

	// default multipliers: the replacement floor binds
	floor := feeB + (int64(cancelVSize)*1_000+999)/1_000
	require.Equal(t, floor, feeOf(cp))

	// a large multiplier: the rate term binds
	cp.CancelFeeMultiplierPct = 1_000
	require.Equal(t, ceilFee(cancelVSize, p.BaseFeeRate, 1_000), feeOf(cp))
	require.Greater(t, feeOf(cp), floor)

	// a higher incremental relay fee raises the floor, exactly
	cp.CancelFeeMultiplierPct = 0
	cp.IncrementalRelayFee = 5_000
	require.Equal(t, feeB+(int64(cancelVSize)*5_000+999)/1_000, feeOf(cp))

	// a zero floor leaves the batch fee as the floor
	cp.IncrementalRelayFee = 1
	require.Equal(t, feeB+1, feeOf(cp))
}

func TestBuildCancelIsDeterministicAndPure(t *testing.T) {
	t.Parallel()

	p := payoutParams(t)
	batch := mustBuild(t, p)
	before := encoded(t, batch)

	cp := txbuilder.CancelParams{BatchID: p.BatchID, SigningHeight: p.SigningHeight, BaseFeeRate: p.BaseFeeRate}

	first, err := txbuilder.BuildCancel(batch, cp)
	require.NoError(t, err)

	second, err := txbuilder.BuildCancel(batch, cp)
	require.NoError(t, err)

	require.Equal(t, first.TxHash(), second.TxHash())
	require.Equal(t, batch.Cancel.TxHash(), first.TxHash(), "the same as the cancel of the batch")
	require.Equal(t, before, encoded(t, batch), "the batch is not modified")

	// a batch without its cancel gives the same cancel
	bare := *batch
	bare.Cancel = nil

	third, err := txbuilder.BuildCancel(&bare, cp)
	require.NoError(t, err)
	require.Equal(t, first.TxHash(), third.TxHash())
}

func TestBuildCancelLockTime(t *testing.T) {
	t.Parallel()

	p := payoutParams(t)
	batch := mustBuild(t, p)

	for _, tc := range []struct {
		signing, after uint32
		want           uint32
	}{
		{880_002, 0, 880_008}, {880_002, 6, 880_008}, {880_002, 1, 880_003}, {880_000, 6, 880_006}, {880_100, 144, 880_244},
	} {
		cancel, err := txbuilder.BuildCancel(batch, txbuilder.CancelParams{
			BatchID: 1, SigningHeight: tc.signing, CancelAfterBlocks: tc.after, BaseFeeRate: 2_000,
		})
		require.NoError(t, err)
		require.Equal(t, tc.want, cancel.LockTime)
	}

	// the batch's own nLockTime is the reference height, not the cancel's
	require.Equal(t, p.Height, batch.Tx.LockTime)
}

func TestBuildCancelFeePool(t *testing.T) {
	t.Parallel()

	rich := payoutParams(t)
	rich.FeeUtxos = testUtxos("fee", 1, 10_000_000)
	_, cancelFee, err := txbuilder.Fees(mustBuild(t, rich))
	require.NoError(t, err)

	p := payoutParams(t)
	p.FeeUtxos = testUtxos("fee", 1, cancelFee+240+330)
	batch := mustBuild(t, p)

	cp := txbuilder.CancelParams{BatchID: p.BatchID, SigningHeight: p.SigningHeight, BaseFeeRate: p.BaseFeeRate}

	// the same inputs cannot pay a cancel at a higher base rate
	cp.BaseFeeRate = 20_000
	cp.CancelFeeMultiplierPct = 1_000

	_, err = txbuilder.BuildCancel(batch, cp)
	require.ErrorIs(t, err, txbuilder.ErrFeePoolInsufficient)

	// a fee input that cannot even hold the anchor and dust: only the fee receivers paid b
	small := payoutParams(t)
	small.FeeReceivers = []int64{100_000}
	small.Receivers = []txbuilder.Receiver{{PkScript: p2tr(0xbb), Amount: 60_000}}
	small.BridgingUtxos = testUtxos("bridge", 1, 200_000)
	small.FeeUtxos = testUtxos("fee", 1, 500)

	_, err = txbuilder.BuildBatch(small)
	require.ErrorIs(t, err, txbuilder.ErrFeePoolInsufficient)

	// the batch itself is valid when built by hand with the same shape
	by := *batch
	by.Amounts = append([]int64(nil), batch.Amounts...)
	by.Amounts[len(by.Amounts)-1] = 500
	by.Tx = batch.Tx.Copy()
	by.Tx.TxOut[len(by.Tx.TxOut)-3].Value = 500 - 240 - 1
	by.Cancel = nil

	_, err = txbuilder.BuildCancel(&by, txbuilder.CancelParams{BatchID: 1, SigningHeight: p.SigningHeight, BaseFeeRate: 1_000})
	require.ErrorIs(t, err, txbuilder.ErrFeePoolInsufficient)
}

func TestBuildCancelRejectsInvalidInput(t *testing.T) {
	t.Parallel()

	p := payoutParams(t)
	batch := mustBuild(t, p)
	good := txbuilder.CancelParams{BatchID: 1, SigningHeight: p.SigningHeight, BaseFeeRate: 1_000}

	_, err := txbuilder.BuildCancel(nil, good)
	require.ErrorIs(t, err, txbuilder.ErrInvalidParams)

	_, err = txbuilder.BuildCancel(&wallet.Batch{}, good)
	require.ErrorIs(t, err, txbuilder.ErrInvalidParams)

	for _, mutate := range []func(c *txbuilder.CancelParams){
		func(c *txbuilder.CancelParams) { c.BaseFeeRate = 0 },
		func(c *txbuilder.CancelParams) { c.BaseFeeRate = txbuilder.MaxBaseFeeRate + 1 },
		func(c *txbuilder.CancelParams) { c.CancelFeeMultiplierPct = 99 },
		func(c *txbuilder.CancelParams) { c.CancelFeeMultiplierPct = 1_001 },
		func(c *txbuilder.CancelParams) { c.IncrementalRelayFee = -1 },
		func(c *txbuilder.CancelParams) { c.SigningHeight = 499_999_999 },
	} {
		c := good
		mutate(&c)

		_, err := txbuilder.BuildCancel(batch, c)
		require.ErrorIs(t, err, txbuilder.ErrInvalidParams)
	}

	// a batch with no fee input has nothing to cancel with
	bridgingOnly := &wallet.Batch{
		Tx: wire.NewMsgTx(3), Amounts: []int64{100_000}, Groups: []wallet.InputGroup{wallet.GroupBridging},
		Bridge: batch.Bridge, Fee: batch.Fee,
	}
	bridgingOnly.Tx.AddTxIn(wire.NewTxIn(&batch.Tx.TxIn[0].PreviousOutPoint, nil, nil))
	bridgingOnly.Tx.AddTxOut(wire.NewTxOut(90_000, p.Bridge.PkScript()))

	_, err = txbuilder.BuildCancel(bridgingOnly, good)
	require.ErrorIs(t, err, txbuilder.ErrInvalidParams)

	// amounts that do not match the inputs
	broken := *batch
	broken.Amounts = batch.Amounts[:1]

	_, err = txbuilder.BuildCancel(&broken, good)
	require.ErrorIs(t, err, txbuilder.ErrInvalidParams)

	// outputs above the inputs
	rich := *batch
	rich.Tx = batch.Tx.Copy()
	rich.Tx.TxOut[0].Value = 1_000_000_000

	_, err = txbuilder.BuildCancel(&rich, good)
	require.ErrorIs(t, err, txbuilder.ErrInvalidParams)
}

func TestFees(t *testing.T) {
	t.Parallel()

	p := payoutParams(t)
	batch := mustBuild(t, p)

	fee, cancelFee, err := txbuilder.Fees(batch)
	require.NoError(t, err)
	require.Positive(t, fee)
	require.Greater(t, cancelFee, fee)

	var feeIn int64

	for i, g := range batch.Groups {
		if g == wallet.GroupFee {
			feeIn += batch.Amounts[i]
		}
	}

	require.Equal(t, feeIn-sumValues(batch.Cancel.TxOut), cancelFee)

	// without a cancel
	bare := *batch
	bare.Cancel = nil

	got, none, err := txbuilder.Fees(&bare)
	require.NoError(t, err)
	require.Equal(t, fee, got)
	require.Zero(t, none)

	// errors
	_, _, err = txbuilder.Fees(nil)
	require.ErrorIs(t, err, txbuilder.ErrInvalidParams)

	overspend := *batch
	overspend.Tx = batch.Tx.Copy()
	overspend.Tx.TxOut[0].Value += 1_000_000_000

	_, _, err = txbuilder.Fees(&overspend)
	require.ErrorIs(t, err, txbuilder.ErrInvalidParams)

	overspendCancel := *batch
	overspendCancel.Cancel = batch.Cancel.Copy()
	overspendCancel.Cancel.TxOut[0].Value += 1_000_000_000

	_, _, err = txbuilder.Fees(&overspendCancel)
	require.ErrorIs(t, err, txbuilder.ErrInvalidParams)
}

// TestBuildCancelRefusesALockTimeThatDoesNotExceedTheBatch: a cancel final no later than b
// could never be the replacement the protocol relies on.
func TestBuildCancelRefusesALockTimeThatDoesNotExceedTheBatch(t *testing.T) {
	t.Parallel()

	p := payoutParams(t)
	batch := mustBuild(t, p)

	lock := batch.Tx.LockTime

	for _, tc := range []struct {
		signing, after uint32
		ok             bool
	}{
		{100, 0, false},      // far below
		{lock - 6, 0, false}, // equal, default 6 blocks
		{lock - 5, 0, true},  // one above
		{lock - 1, 1, false}, // equal, explicit 1 block
		{lock, 1, true},      // one above
	} {
		_, err := txbuilder.BuildCancel(batch, txbuilder.CancelParams{
			BatchID: 1, SigningHeight: tc.signing, CancelAfterBlocks: tc.after, BaseFeeRate: 1_000,
		})
		if tc.ok {
			require.NoError(t, err)

			continue
		}

		require.ErrorIs(t, err, txbuilder.ErrInvalidParams, "signing %d after %d", tc.signing, tc.after)
	}
}
