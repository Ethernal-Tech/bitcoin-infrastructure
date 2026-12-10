package txbuilder_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
)

// ceilFee is the fee formula written out in integers, independent of the builder's helpers.
func ceilFee(vsize int, baseSatPerKvB, pct int64) int64 {
	num := int64(vsize) * baseSatPerKvB * pct
	den := int64(100_000)

	return (num + den - 1) / den
}

func sumValues(outs []*wire.TxOut) int64 {
	var sum int64
	for _, o := range outs {
		sum += o.Value
	}

	return sum
}

func TestBuildBatchStructure(t *testing.T) {
	t.Parallel()

	p := payoutParams(t)
	batch := mustBuild(t, p)
	tx := batch.Tx

	require.Equal(t, int32(3), tx.Version)
	require.Equal(t, p.Height, tx.LockTime)

	// two bridging inputs (80,000 cover 75,000 + 2,000), then the fee input
	require.Len(t, tx.TxIn, 3)
	require.Equal(t, []wallet.InputGroup{wallet.GroupBridging, wallet.GroupBridging, wallet.GroupFee}, batch.Groups)

	for _, in := range tx.TxIn {
		require.Equal(t, uint32(0xfffffffd), in.Sequence)
		require.Empty(t, in.SignatureScript)
		require.Empty(t, in.Witness)
	}

	// outputs: receivers sorted by script (P2WPKH 0x00.. before P2TR 0x51..), bridging change,
	// fee change, anchor, tag
	require.Len(t, tx.TxOut, 6)
	require.Equal(t, p2wpkh(0xaa), tx.TxOut[0].PkScript)
	require.Equal(t, int64(15_000), tx.TxOut[0].Value)
	require.Equal(t, p2tr(0xbb), tx.TxOut[1].PkScript)
	require.Equal(t, int64(60_000), tx.TxOut[1].Value)
	require.Equal(t, p.Bridge.PkScript(), tx.TxOut[2].PkScript)
	require.Equal(t, int64(80_000-75_000-2_000), tx.TxOut[2].Value)
	require.Equal(t, p.Fee.PkScript(), tx.TxOut[3].PkScript)
	require.Equal(t, []byte{0x51, 0x02, 0x4e, 0x73}, tx.TxOut[4].PkScript)
	require.Equal(t, int64(240), tx.TxOut[4].Value)
	require.Equal(t, int64(0), tx.TxOut[5].Value)

	id, ok := txbuilder.ParseBatchTag(tx.TxOut[5].PkScript)
	require.True(t, ok)
	require.Equal(t, p.BatchID, id)

	// every output is standard and above dust
	for _, o := range tx.TxOut[:4] {
		require.NoError(t, txbuilder.ValidateOutput(o.PkScript, o.Value))
	}

	// the pair is a complete batch record
	require.NotNil(t, batch.Cancel)
	require.Same(t, p.Bridge, batch.Bridge)
	require.Same(t, p.Fee, batch.Fee)
}

// TestBuildBatchFeeIsExactAndOnlyFromFeeInputs checks the accounting: the bridging side pays
// the receivers and the fee receivers and nothing else, the fee pool pays the network fee and
// the anchor, and the fee is the exact vsize times 1.20 of the base rate, rounded up.
func TestBuildBatchFeeIsExactAndOnlyFromFeeInputs(t *testing.T) {
	t.Parallel()

	for _, rate := range []int64{1, 999, 1_000, 1_234, 2_000, 16_667, 100_000} {
		p := payoutParams(t)
		p.BaseFeeRate = rate
		p.FeeUtxos = testUtxos("fee", 1, 50_000_000)

		batch := mustBuild(t, p)

		vsize, cancelVSize, err := batch.SignedVSize()
		require.NoError(t, err)

		fee, cancelFee, err := txbuilder.Fees(batch)
		require.NoError(t, err)
		// never below the minimum relay rate of 1 sat/vB
		require.Equal(t, max(ceilFee(vsize, rate, 120), int64(vsize)), fee, "rate %d", rate)

		floor := fee + (int64(cancelVSize)*txbuilder.DefaultIncrementalRelayFee+999)/1000
		require.Equal(t, max(ceilFee(cancelVSize, rate, 175), int64(cancelVSize), floor), cancelFee, "rate %d", rate)

		// bridging side: inputs - receivers - fee receivers = bridging change
		var bridgingIn, feeIn int64

		for i, g := range batch.Groups {
			if g == wallet.GroupBridging {
				bridgingIn += batch.Amounts[i]
			} else {
				feeIn += batch.Amounts[i]
			}
		}

		receivers := sumValues(batch.Tx.TxOut[:2])
		require.Equal(t, int64(75_000), receivers)
		require.Equal(t, bridgingIn-receivers-2_000, batch.Tx.TxOut[2].Value)

		// fee side: fee inputs + fee receivers - fee - anchor = fee change
		require.Equal(t, feeIn+2_000-fee-txbuilder.AnchorValue, batch.Tx.TxOut[3].Value)

		// everything balances: inputs = outputs + fee
		require.Equal(t, bridgingIn+feeIn, sumValues(batch.Tx.TxOut)+fee)
	}
}

// TestBuildBatchRateDoesNotTouchBridgingSide: the base rate moves only the fee change.
func TestBuildBatchRateDoesNotTouchBridgingSide(t *testing.T) {
	t.Parallel()

	low, high := payoutParams(t), payoutParams(t)
	low.BaseFeeRate, high.BaseFeeRate = 1_000, 100_000

	a, b := mustBuild(t, low), mustBuild(t, high)

	require.Equal(t, a.Tx.TxOut[:3], b.Tx.TxOut[:3])
	require.Greater(t, a.Tx.TxOut[3].Value, b.Tx.TxOut[3].Value)
}

func TestBuildBatchIsDeterministic(t *testing.T) {
	t.Parallel()

	base := payoutParams(t)
	base.BridgingUtxos = testUtxos("bridge", 12, 10_000)
	base.FeeUtxos = append(testUtxos("fee", 3, 900_000), testUtxo("fee-small", 1, 900_000))
	base.Receivers = []txbuilder.Receiver{
		{PkScript: p2tr(0xbb), Amount: 40_000},
		{PkScript: p2wpkh(0xaa), Amount: 15_000},
		{PkScript: p2tr(0xbb), Amount: 5_000},
		{PkScript: p2pkh(0x01), Amount: 20_000},
		{PkScript: p2wpkh(0xaa), Amount: 1_000},
	}
	base.MaxFeeUtxoCount = 2
	base.MinBridgingInputs = 7

	want := mustBuild(t, base)
	wantRecord := encoded(t, want)

	for seed := range uint64(20) {
		p := base
		p.Receivers = shuffled(seed, base.Receivers)
		p.BridgingUtxos = shuffled(seed+100, base.BridgingUtxos)
		p.FeeUtxos = shuffled(seed+200, base.FeeUtxos)
		p.FeeReceivers = shuffled(seed+300, base.FeeReceivers)

		got := mustBuild(t, p)

		require.Equal(t, wantRecord, encoded(t, got), "seed %d", seed)
		require.Equal(t, want.Tx.TxHash(), got.Tx.TxHash())
		require.Equal(t, want.Cancel.TxHash(), got.Cancel.TxHash())
	}

	// independent builds of the same inputs, fresh scripts included, give the same bytes
	again := payoutParams(t)
	again.BridgingUtxos, again.FeeUtxos = base.BridgingUtxos, base.FeeUtxos
	again.Receivers, again.MaxFeeUtxoCount, again.MinBridgingInputs = base.Receivers, 2, 7

	require.Equal(t, wantRecord, encoded(t, mustBuild(t, again)))
}

func TestBuildBatchDoesNotModifyItsInputs(t *testing.T) {
	t.Parallel()

	p := payoutParams(t)
	p.BridgingUtxos = shuffled(5, testUtxos("bridge", 6, 30_000))
	p.Receivers = shuffled(6, []txbuilder.Receiver{
		{PkScript: p2tr(0xbb), Amount: 40_000}, {PkScript: p2tr(0xbb), Amount: 5_000}, {PkScript: p2wpkh(0xaa), Amount: 9_000},
	})

	utxos := slices.Clone(p.BridgingUtxos)
	receivers := make([]txbuilder.Receiver, len(p.Receivers))

	for i, r := range p.Receivers {
		receivers[i] = txbuilder.Receiver{PkScript: bytes.Clone(r.PkScript), Amount: r.Amount}
	}

	batch := mustBuild(t, p)

	require.Equal(t, utxos, p.BridgingUtxos)
	require.Equal(t, receivers, p.Receivers)

	// the output scripts do not alias the caller's receivers
	batch.Tx.TxOut[0].PkScript[2] ^= 0xff

	require.Equal(t, receivers, p.Receivers)
}

func TestBuildBatchAggregatesReceiversPerScript(t *testing.T) {
	t.Parallel()

	p := payoutParams(t)
	p.Receivers = []txbuilder.Receiver{
		{PkScript: p2wpkh(0xaa), Amount: 200},
		{PkScript: p2tr(0xbb), Amount: 10_000},
		{PkScript: p2wpkh(0xaa), Amount: 100},
		{PkScript: p2wpkh(0x01), Amount: 5_000},
		{PkScript: p2tr(0xbb), Amount: 2_000},
	}

	batch := mustBuild(t, p)
	outs := batch.Tx.TxOut

	// 200 + 100 aggregate to 300 sat, above the P2WPKH dust limit of 294, though each part is
	// below it; the outputs are one per script, sorted by script
	require.Equal(t, p2wpkh(0x01), outs[0].PkScript)
	require.Equal(t, int64(5_000), outs[0].Value)
	require.Equal(t, p2wpkh(0xaa), outs[1].PkScript)
	require.Equal(t, int64(300), outs[1].Value)
	require.Equal(t, p2tr(0xbb), outs[2].PkScript)
	require.Equal(t, int64(12_000), outs[2].Value)
	require.Equal(t, p.Bridge.PkScript(), outs[3].PkScript)
}

func TestBuildBatchSortsEqualScriptsByAmountWhenOrderedBeforeMerging(t *testing.T) {
	t.Parallel()

	a := payoutParams(t)
	b := payoutParams(t)
	a.Receivers = []txbuilder.Receiver{{PkScript: p2tr(0xbb), Amount: 1_000}, {PkScript: p2tr(0xbb), Amount: 2_000}}
	b.Receivers = []txbuilder.Receiver{{PkScript: p2tr(0xbb), Amount: 2_000}, {PkScript: p2tr(0xbb), Amount: 1_000}}

	require.Equal(t, encoded(t, mustBuild(t, a)), encoded(t, mustBuild(t, b)))
}

func TestBuildBatchBridgingChange(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		bridgingIn int64
		wantChange bool
	}{
		{name: "exact", bridgingIn: 77_000},
		{name: "remainder at dust is an output", bridgingIn: 77_000 + 330, wantChange: true},
		{name: "large remainder", bridgingIn: 90_000, wantChange: true},
	} {
		p := payoutParams(t)
		p.BridgingUtxos = []provider.Utxo{testUtxo("one", 0, tc.bridgingIn)}

		batch := mustBuild(t, p)

		var change *wire.TxOut

		for _, o := range batch.Tx.TxOut {
			if bytes.Equal(o.PkScript, p.Bridge.PkScript()) {
				change = o
			}
		}

		if tc.wantChange {
			require.NotNil(t, change, tc.name)
			require.Equal(t, tc.bridgingIn-77_000, change.Value, tc.name)
			require.Len(t, batch.Tx.TxOut, 6, tc.name)
		} else {
			require.Nil(t, change, tc.name)
			require.Len(t, batch.Tx.TxOut, 5, tc.name)
		}

		fee, _, err := txbuilder.Fees(batch)
		require.NoError(t, err)

		feeChange := batch.Tx.TxOut[len(batch.Tx.TxOut)-3].Value
		require.Equal(t, int64(1_000_000+2_000)-fee-240, feeChange, tc.name)
	}
}

// TestBuildBatchNeverLeavesADustRemainderOnTheBridgingSide: the bridging address loses exactly
// the receivers and the fee receivers. A remainder between 0 and dust is neither an output nor
// a gift to the fee address: more UTXOs are selected so that the change reaches dust.
func TestBuildBatchNeverLeavesADustRemainderOnTheBridgingSide(t *testing.T) {
	t.Parallel()

	// need is 77,000: 1 sat short of an output, and exactly 1 sat above need
	for _, remainder := range []int64{1, 100, 329} {
		p := payoutParams(t)
		p.BridgingUtxos = []provider.Utxo{testUtxo("a", 0, 77_000+remainder), testUtxo("b", 0, 50_000)}

		batch := mustBuild(t, p)
		requireBridgingExact(t, batch, p, 77_000)

		// the selection took both UTXOs, and the change is the larger remainder
		require.Len(t, batch.Tx.TxIn, 3, "remainder %d", remainder)
		require.Equal(t, 77_000+remainder+50_000-77_000, batch.Tx.TxOut[2].Value)
	}

	// with nothing more to select the build fails with a typed error: it is not given to the fee
	p := payoutParams(t)
	p.BridgingUtxos = []provider.Utxo{testUtxo("only", 0, 77_000+329)}

	_, err := txbuilder.BuildBatch(p)
	require.ErrorIs(t, err, txbuilder.ErrBridgingChangeDust)

	// a UTXO that costs more to spend than it holds does not help either
	p.BridgingUtxos = append(p.BridgingUtxos, testUtxo("tiny", 0, 200))

	_, err = txbuilder.BuildBatch(p)
	require.ErrorIs(t, err, txbuilder.ErrBridgingChangeDust)
}

// requireBridgingExact checks that the bridging side loses exactly need and the fee side pays
// the whole network fee.
func requireBridgingExact(t *testing.T, batch *wallet.Batch, p txbuilder.BatchParams, need int64) {
	t.Helper()

	var bridgingIn int64

	for i, g := range batch.Groups {
		if g == wallet.GroupBridging {
			bridgingIn += batch.Amounts[i]
		}
	}

	var bridgingOut int64

	for _, o := range batch.Tx.TxOut {
		if bytes.Equal(o.PkScript, p.Bridge.PkScript()) {
			bridgingOut += o.Value
		}
	}

	require.Equal(t, need, bridgingIn-bridgingOut, "the bridging address loses exactly the receivers and fee receivers")
}

func TestBuildBatchFeePool(t *testing.T) {
	t.Parallel()

	rich := payoutParams(t)
	rich.FeeUtxos = testUtxos("fee", 1, 10_000_000)

	ref := mustBuild(t, rich)

	fee, cancelFee, err := txbuilder.Fees(ref)
	require.NoError(t, err)
	require.Greater(t, cancelFee, fee)

	// the fee inputs must pay the cancel, the anchor and a fee change at dust: that is the
	// binding rule (the cancel pays more than the batch)
	const anchorAndDust = 240 + 330

	t.Run("exactly enough", func(t *testing.T) {
		t.Parallel()

		p := payoutParams(t)
		p.FeeUtxos = testUtxos("fee", 1, cancelFee+anchorAndDust)

		batch := mustBuild(t, p)

		_, got, err := txbuilder.Fees(batch)
		require.NoError(t, err)
		require.Equal(t, cancelFee, got)
		require.Equal(t, int64(330), batch.Cancel.TxOut[0].Value)
	})

	t.Run("one satoshi short", func(t *testing.T) {
		t.Parallel()

		p := payoutParams(t)
		p.FeeUtxos = testUtxos("fee", 1, cancelFee+anchorAndDust-1)

		_, err := txbuilder.BuildBatch(p)
		require.ErrorIs(t, err, txbuilder.ErrFeePoolInsufficient)
	})

	t.Run("fee receivers count for the batch but not for the cancel", func(t *testing.T) {
		t.Parallel()

		p := payoutParams(t)
		p.FeeReceivers = []int64{500_000}
		p.Receivers = []txbuilder.Receiver{{PkScript: p2tr(0xbb), Amount: 60_000}}
		p.BridgingUtxos = testUtxos("bridge", 1, 600_000)
		p.FeeUtxos = testUtxos("fee", 1, fee) // pays b with the fee receivers, cannot pay the cancel

		_, err := txbuilder.BuildBatch(p)
		require.ErrorIs(t, err, txbuilder.ErrFeePoolInsufficient)
	})

	t.Run("no fee UTXO", func(t *testing.T) {
		t.Parallel()

		p := payoutParams(t)
		p.FeeUtxos = nil

		_, err := txbuilder.BuildBatch(p)
		require.ErrorIs(t, err, txbuilder.ErrFeePoolInsufficient)
	})

	t.Run("a larger bridging UTXO set does not help", func(t *testing.T) {
		t.Parallel()

		p := payoutParams(t)
		p.BridgingUtxos = testUtxos("bridge", 50, 1_000_000)
		p.FeeUtxos = testUtxos("fee", 1, 600)

		_, err := txbuilder.BuildBatch(p)
		require.ErrorIs(t, err, txbuilder.ErrFeePoolInsufficient)
	})
}

func TestBuildBatchAddsFeeInputsUpToTheMaximum(t *testing.T) {
	t.Parallel()

	rich := payoutParams(t)
	rich.FeeUtxos = testUtxos("fee", 1, 10_000_000)

	_, cancelFee, err := txbuilder.Fees(mustBuild(t, rich))
	require.NoError(t, err)

	// one such UTXO cannot pay the cancel, two can, though each input makes both transactions
	// larger
	small := []provider.Utxo{
		testUtxo("fee-a", 0, cancelFee+300), testUtxo("fee-b", 0, cancelFee+300), testUtxo("fee-c", 0, cancelFee+300),
	}

	p := payoutParams(t)
	p.FeeUtxos = small

	_, err = txbuilder.BuildBatch(p)
	require.ErrorIs(t, err, txbuilder.ErrFeePoolInsufficient, "MaxFeeUtxoCount defaults to 1")

	p.MaxFeeUtxoCount = 3
	batch := mustBuild(t, p)

	require.Equal(t, []wallet.InputGroup{
		wallet.GroupBridging, wallet.GroupBridging, wallet.GroupFee, wallet.GroupFee,
	}, batch.Groups, "the fewest fee inputs that pay")

	// cancel_b spends exactly the fee inputs, in b's order
	require.Len(t, batch.Cancel.TxIn, 2)
	require.Equal(t, batch.Tx.TxIn[2].PreviousOutPoint, batch.Cancel.TxIn[0].PreviousOutPoint)
	require.Equal(t, batch.Tx.TxIn[3].PreviousOutPoint, batch.Cancel.TxIn[1].PreviousOutPoint)

	// the fee inputs are sorted by outpoint
	require.LessOrEqual(t, bytes.Compare(
		reversed(batch.Tx.TxIn[2].PreviousOutPoint.Hash[:]), reversed(batch.Tx.TxIn[3].PreviousOutPoint.Hash[:])), 0)

	p.MaxFeeUtxoCount = 2
	require.Equal(t, encoded(t, batch), encoded(t, mustBuild(t, p)))

	// with a pool that is too small for any number of inputs the error stays a fee pool error
	p.FeeUtxos = []provider.Utxo{testUtxo("a", 0, 400), testUtxo("b", 0, 400), testUtxo("c", 0, 400)}
	p.MaxFeeUtxoCount = 3

	_, err = txbuilder.BuildBatch(p)
	require.ErrorIs(t, err, txbuilder.ErrFeePoolInsufficient)
}

func reversed(in []byte) []byte {
	out := slices.Clone(in)
	slices.Reverse(out)

	return out
}

func TestBuildBatchPrefersTheLargestFeeUtxo(t *testing.T) {
	t.Parallel()

	p := payoutParams(t)
	p.FeeUtxos = []provider.Utxo{
		testUtxo("fee-small", 0, 5_000), testUtxo("fee-big", 0, 3_000_000), testUtxo("fee-mid", 0, 70_000),
	}

	batch := mustBuild(t, p)
	require.Len(t, batch.Tx.TxIn, 3)
	require.Equal(t, testUtxo("fee-big", 0, 0).OutPoint, batch.Tx.TxIn[2].PreviousOutPoint)
}

func TestBuildBatchReservedInputs(t *testing.T) {
	t.Parallel()

	p := payoutParams(t)
	reserved := testUtxo("refund", 3, 200_000)
	p.ReservedBridgingInputs = []provider.Utxo{reserved}
	p.Receivers = []txbuilder.Receiver{{PkScript: p2wpkh(0xaa), Amount: 150_000}}
	p.FeeReceivers = []int64{10_000}

	batch := mustBuild(t, p)

	// the reserved UTXO covers the payout and the fee receiver alone: no general UTXO is spent
	require.Len(t, batch.Tx.TxIn, 2)
	require.Equal(t, reserved.OutPoint, batch.Tx.TxIn[0].PreviousOutPoint)
	require.Equal(t, int64(200_000-150_000-10_000), batch.Tx.TxOut[1].Value)

	// a reserved UTXO that is also in the general set is a caller bug
	p.BridgingUtxos = append(p.BridgingUtxos, reserved)

	_, err := txbuilder.BuildBatch(p)
	require.ErrorIs(t, err, txbuilder.ErrDuplicateUtxo)
}

func TestBuildBatchRejectsADuplicateUtxo(t *testing.T) {
	t.Parallel()

	p := payoutParams(t)
	p.BridgingUtxos = append(p.BridgingUtxos, p.BridgingUtxos[0])

	_, err := txbuilder.BuildBatch(p)
	require.ErrorIs(t, err, txbuilder.ErrDuplicateUtxo)

	p = payoutParams(t)
	p.FeeUtxos = []provider.Utxo{p.BridgingUtxos[1]}

	_, err = txbuilder.BuildBatch(p)
	require.ErrorIs(t, err, txbuilder.ErrDuplicateUtxo, "one outpoint cannot be in both groups")
}

func TestBuildBatchConsolidationPadding(t *testing.T) {
	t.Parallel()

	p := payoutParams(t)
	p.BridgingUtxos = testUtxos("bridge", 10, 90_000)

	batch := mustBuild(t, p)
	require.Len(t, batch.Tx.TxIn, 2, "one bridging input covers the payout, plus the fee input")

	p.MinBridgingInputs = 6
	batch = mustBuild(t, p)
	require.Len(t, batch.Tx.TxIn, 7, "padded to 6 bridging inputs")

	// padding stops at the supply of UTXOs
	p.MinBridgingInputs = 50
	batch = mustBuild(t, p)
	require.Len(t, batch.Tx.TxIn, 11)

	// the extra inputs are not lost: they come back as bridging change
	var in int64

	for i, g := range batch.Groups {
		if g == wallet.GroupBridging {
			in += batch.Amounts[i]
		}
	}

	require.Equal(t, in-75_000-2_000, batch.Tx.TxOut[2].Value)
}

func TestBuildBatchEffectiveValue(t *testing.T) {
	t.Parallel()

	// a bridging input of this script weighs 534 WU = 133.5 vB; at 2.4 sat/vB spending it costs
	// ceil(133.5 x 2.4) = 321 sat
	p := payoutParams(t)
	p.BridgingUtxos = []provider.Utxo{
		testUtxo("dust-a", 0, 320), testUtxo("dust-b", 0, 321), testUtxo("ok", 0, 90_000),
	}
	p.MinBridgingInputs = 3

	batch := mustBuild(t, p)

	// the two inputs that cost at least what they hold are not spent, even for padding
	require.Len(t, batch.Tx.TxIn, 2)
	require.Equal(t, int64(90_000), batch.Amounts[0])

	// they cannot make up a shortfall either
	p.BridgingUtxos = []provider.Utxo{testUtxo("ok", 0, 76_900), testUtxo("dust-a", 0, 320), testUtxo("dust-b", 0, 321)}

	_, err := txbuilder.BuildBatch(p)
	require.ErrorIs(t, err, txbuilder.ErrInsufficientFunds)

	// one satoshi above the cost is worth spending
	p.BridgingUtxos = []provider.Utxo{testUtxo("ok", 0, 76_900), testUtxo("edge", 0, 500)}

	batch = mustBuild(t, p)
	require.Len(t, batch.Tx.TxIn, 3)
}

func TestBuildBatchInsufficientBridgingFunds(t *testing.T) {
	t.Parallel()

	p := payoutParams(t)
	p.BridgingUtxos = testUtxos("bridge", 3, 25_000) // 75,000 < 77,000

	_, err := txbuilder.BuildBatch(p)
	require.ErrorIs(t, err, txbuilder.ErrInsufficientFunds)
	require.NotErrorIs(t, err, txbuilder.ErrTooManyInputs)

	p.BridgingUtxos = nil

	_, err = txbuilder.BuildBatch(p)
	require.ErrorIs(t, err, txbuilder.ErrInsufficientFunds)
}

func TestMaxInputsPerBatchFormula(t *testing.T) {
	t.Parallel()

	// total inputs of the largest batch for R P2TR receivers, outputs = R + 2 (bridging change
	// and fee change), per the measured table
	for _, tc := range []struct {
		n, receivers int
		want         int
	}{
		{4, 1, 73}, {4, 2, 73}, {4, 10, 70}, {4, 50, 57},
		{5, 2, 61}, {7, 2, 51}, {7, 10, 49}, {10, 2, 39}, {10, 10, 37}, {10, 50, 30},
		{20, 2, 21}, {20, 10, 20}, {20, 50, 17},
	} {
		_, bridge, _ := testValidators(t, tc.n)

		require.Equal(t, tc.want, txbuilder.MaxInputsPerBatch(tc.receivers+2, bridge), "n=%d R=%d", tc.n, tc.receivers)
	}
}

// TestBuildBatchRespectsTheTRUCInputCap fills a batch to the cap and one input past it.
func TestBuildBatchRespectsTheTRUCInputCap(t *testing.T) {
	t.Parallel()

	for _, n := range []int{4, 7, 10} {
		_, bridge, fee := testValidators(t, n)

		p := payoutParams(t)
		p.Bridge, p.Fee = bridge, fee
		p.Receivers = []txbuilder.Receiver{{PkScript: p2tr(0xbb), Amount: 1}, {PkScript: p2tr(0xcc), Amount: 1}}
		p.FeeReceivers = nil

		// total inputs including the one fee input; the cap applies to the sum
		total := txbuilder.MaxInputsPerBatch(4, bridge)
		bridgingCap := total - 1
		p.BridgingUtxos = testUtxos("bridge", total+5, 10_000)
		p.FeeUtxos = testUtxos("fee", 1, 50_000_000)

		// the payout needs exactly bridgingCap inputs: (bridgingCap-1) x 10,000 + 5,000, split in two
		need := int64(bridgingCap-1)*10_000 + 5_000
		p.Receivers[0].Amount = need / 2
		p.Receivers[1].Amount = need - need/2

		batch := mustBuild(t, p)
		require.Len(t, batch.Tx.TxIn, total, "n=%d fills the cap", n)

		vsize, cancelVSize, err := batch.SignedVSize()
		require.NoError(t, err)
		require.LessOrEqual(t, vsize, 10_000, "n=%d", n)
		require.Greater(t, vsize, 9_700, "n=%d: the cap is tight, not loose", n)
		require.LessOrEqual(t, cancelVSize, 10_000)

		// one more input of need is over the cap, though the UTXOs are there
		p.Receivers[1].Amount += 10_000

		_, err = txbuilder.BuildBatch(p)
		require.ErrorIs(t, err, txbuilder.ErrTooManyInputs, "n=%d", n)
		require.NotErrorIs(t, err, txbuilder.ErrInsufficientFunds)
	}
}

// TestBuildBatchCapCountsEveryOutput: more receivers leave room for fewer inputs.
func TestBuildBatchCapCountsEveryOutput(t *testing.T) {
	t.Parallel()

	p := payoutParams(t)
	p.FeeReceivers = nil
	p.BridgingUtxos = testUtxos("bridge", 80, 10_000)
	p.FeeUtxos = testUtxos("fee", 1, 50_000_000)

	receivers := make([]txbuilder.Receiver, 0, 50)

	for i := range 50 {
		receivers = append(receivers, txbuilder.Receiver{PkScript: p2tr(byte(i + 1)), Amount: 10_000})
	}

	// 50 receivers need 50 bridging inputs
	p.Receivers = receivers

	batch := mustBuild(t, p)
	require.Len(t, batch.Tx.TxIn, 51)

	// one more P2TR receiver of 60,000 sat: 53 outputs leave room for 57 inputs in all
	p.Receivers = append(slices.Clone(receivers), txbuilder.Receiver{PkScript: p2tr(0x99), Amount: 60_000})

	batch = mustBuild(t, p)
	require.Len(t, batch.Tx.TxIn, 57)

	p.Receivers[50].Amount += 10_000

	_, err := txbuilder.BuildBatch(p)
	require.ErrorIs(t, err, txbuilder.ErrTooManyInputs)
}

func TestBuildBatchTooManyOutputs(t *testing.T) {
	t.Parallel()

	p := payoutParams(t)
	p.FeeReceivers = nil
	p.BridgingUtxos = testUtxos("bridge", 3, 100_000_000)

	p.Receivers = nil

	for i := range 300 {
		script := p2tr(0x01)
		script[2], script[3] = byte(i), byte(i>>8)

		p.Receivers = append(p.Receivers, txbuilder.Receiver{PkScript: script, Amount: 400})
	}

	_, err := txbuilder.BuildBatch(p)
	require.ErrorIs(t, err, txbuilder.ErrTooManyOutputs, "300 outputs leave no room for an input")
	require.NotErrorIs(t, err, txbuilder.ErrTooManyInputs)
}

func TestBuildBatchRejectsNonStandardAndDustReceivers(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		script []byte
		amount int64
		err    error
	}{
		{"P2PK", append(append([]byte{33}, bytes.Repeat([]byte{2}, 33)...), 0xac), 100_000, txbuilder.ErrNonStandardScript},
		{"bare multisig", []byte{0x51, 33, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2,
			2, 0x51, 0xae}, 100_000, txbuilder.ErrNonStandardScript},
		{"OP_RETURN", []byte{0x6a, 4, 1, 2, 3, 4}, 100_000, txbuilder.ErrNonStandardScript},
		{"arbitrary script", []byte{0x51, 0x51, 0x93}, 100_000, txbuilder.ErrNonStandardScript},
		{"P2PKH dust", p2pkh(1), 545, txbuilder.ErrDustOutput},
		{"P2SH dust", p2sh(1), 539, txbuilder.ErrDustOutput},
		{"P2WPKH dust", p2wpkh(1), 293, txbuilder.ErrDustOutput},
		{"P2WSH dust", p2wsh(1), 329, txbuilder.ErrDustOutput},
		{"P2TR dust", p2tr(1), 329, txbuilder.ErrDustOutput},
	} {
		p := payoutParams(t)
		p.Receivers = []txbuilder.Receiver{{PkScript: tc.script, Amount: tc.amount}, {PkScript: p2tr(0xbb), Amount: 60_000}}

		_, err := txbuilder.BuildBatch(p)
		require.ErrorIs(t, err, tc.err, tc.name)
	}

	// each class is accepted at its limit
	for _, tc := range []struct {
		script []byte
		limit  int64
	}{{p2pkh(1), 546}, {p2sh(1), 540}, {p2wpkh(1), 294}, {p2wsh(1), 330}, {p2tr(1), 330}} {
		p := payoutParams(t)
		p.Receivers = []txbuilder.Receiver{{PkScript: tc.script, Amount: tc.limit}, {PkScript: p2tr(0xbb), Amount: 60_000}}

		batch := mustBuild(t, p)
		require.NoError(t, batch.Validate())
	}
}

func TestBuildBatchRejectsInvalidParams(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		mutate func(p *txbuilder.BatchParams)
	}{
		{"zero rate", func(p *txbuilder.BatchParams) { p.BaseFeeRate = 0 }},
		{"negative rate", func(p *txbuilder.BatchParams) { p.BaseFeeRate = -5 }},
		{"rate above the maximum", func(p *txbuilder.BatchParams) { p.BaseFeeRate = txbuilder.MaxBaseFeeRate + 1 }},
		{"no receivers", func(p *txbuilder.BatchParams) { p.Receivers = nil }},
		{"empty receiver script", func(p *txbuilder.BatchParams) { p.Receivers[0].PkScript = nil }},
		{"zero receiver amount", func(p *txbuilder.BatchParams) { p.Receivers[0].Amount = 0 }},
		{"negative receiver amount", func(p *txbuilder.BatchParams) { p.Receivers[0].Amount = -1 }},
		{"receiver amount above the supply", func(p *txbuilder.BatchParams) { p.Receivers[0].Amount = 21_000_000_00_000_001 }},
		{"receivers above the supply", func(p *txbuilder.BatchParams) {
			p.Receivers = []txbuilder.Receiver{
				{PkScript: p2tr(1), Amount: 20_000_000_00_000_000}, {PkScript: p2tr(2), Amount: 20_000_000_00_000_000},
			}
		}},
		{"negative fee receiver", func(p *txbuilder.BatchParams) { p.FeeReceivers = []int64{-1} }},
		{"fee receivers above the supply", func(p *txbuilder.BatchParams) {
			p.FeeReceivers = []int64{21_000_000_00_000_000, 1}
		}},
		{"no bridge script", func(p *txbuilder.BatchParams) { p.Bridge = nil }},
		{"no fee script", func(p *txbuilder.BatchParams) { p.Fee = nil }},
		{"height is a timestamp", func(p *txbuilder.BatchParams) { p.Height = 500_000_000 }},
		{"cancel height is a timestamp", func(p *txbuilder.BatchParams) { p.SigningHeight = 499_999_995 }},
		{"multiplier below 1", func(p *txbuilder.BatchParams) { p.BatchFeeMultiplierPct = 99 }},
		{"multiplier too high", func(p *txbuilder.BatchParams) { p.CancelFeeMultiplierPct = 1_001 }},
		{"negative incremental fee", func(p *txbuilder.BatchParams) { p.IncrementalRelayFee = -1 }},
		{"too many fee inputs", func(p *txbuilder.BatchParams) { p.MaxFeeUtxoCount = 41 }},
		{"negative padding", func(p *txbuilder.BatchParams) { p.MinBridgingInputs = -1 }},
		{"zero-value UTXO", func(p *txbuilder.BatchParams) { p.BridgingUtxos[0].Value = 0 }},
		{"UTXO above the supply", func(p *txbuilder.BatchParams) { p.FeeUtxos[0].Value = 21_000_000_00_000_001 }},
		{"bridge and fee share a key", func(p *txbuilder.BatchParams) { p.Fee = p.Bridge }},
	} {
		p := payoutParams(t)
		tc.mutate(&p)

		_, err := txbuilder.BuildBatch(p)
		require.Error(t, err, tc.name)

		if tc.name != "bridge and fee share a key" {
			require.ErrorIs(t, err, txbuilder.ErrInvalidParams, tc.name)
		}
	}
}

func TestBuildBatchDefaults(t *testing.T) {
	t.Parallel()

	implicit := payoutParams(t)
	explicit := payoutParams(t)
	explicit.IncrementalRelayFee = 1_000
	explicit.BatchFeeMultiplierPct = 120
	explicit.CancelFeeMultiplierPct = 175
	explicit.CancelAfterBlocks = 6
	explicit.MaxFeeUtxoCount = 1

	require.Equal(t, encoded(t, mustBuild(t, implicit)), encoded(t, mustBuild(t, explicit)))
	require.Equal(t, implicit.SigningHeight+6, mustBuild(t, implicit).Cancel.LockTime)
}

func TestBuildBatchMultipliers(t *testing.T) {
	t.Parallel()

	p := payoutParams(t)
	p.BatchFeeMultiplierPct = 100
	p.FeeUtxos = testUtxos("fee", 1, 50_000_000)

	batch := mustBuild(t, p)
	vsize, _, err := batch.SignedVSize()
	require.NoError(t, err)

	fee, _, err := txbuilder.Fees(batch)
	require.NoError(t, err)
	require.Equal(t, ceilFee(vsize, p.BaseFeeRate, 100), fee)
}

// goldenBatch is a batch record produced by the reference implementation.
type goldenBatch struct {
	Name       string `json:"name"`
	RecordHex  string `json:"record_hex"`
	BatchTxid  string `json:"batch_txid"`
	CancelTxid string `json:"cancel_txid"`
}

// TestBuildBatchMatchesReferenceRecords rebuilds three batches of the reference implementation
// from their inputs and requires the same bytes, byte for byte, txids included.
func TestBuildBatchMatchesReferenceRecords(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("testdata/batch_golden.json")
	require.NoError(t, err)

	var golden []goldenBatch

	require.NoError(t, json.Unmarshal(raw, &golden))
	require.Len(t, golden, 3)

	type spec struct {
		n          int
		bridgeIns  []int64
		feeIns     []int64
		receivers  []txbuilder.Receiver
		base       int64
		batchID    uint64
		height, hb uint32
	}

	specs := map[string]spec{
		"n4-2in-2out": {
			n: 4, bridgeIns: []int64{30_000_000, 50_000_000}, feeIns: []int64{1_000_000},
			receivers: []txbuilder.Receiver{{PkScript: p2tr(0xbb), Amount: 60_000_000}, {PkScript: p2wpkh(0xaa), Amount: 15_000_000}},
			base:      2_000, batchID: 1, height: 880_000, hb: 880_002,
		},
		"n7-3in-1out": {
			n: 7, bridgeIns: []int64{10_000_000, 20_000_000, 5_000_000}, feeIns: []int64{2_000_000},
			receivers: []txbuilder.Receiver{{PkScript: p2tr(0xcc), Amount: 33_000_000}},
			base:      10_000, batchID: 2, height: 880_010, hb: 880_012,
		},
		"n20-1in-1out": {
			n: 20, bridgeIns: []int64{100_000_000}, feeIns: []int64{3_000_000},
			receivers: []txbuilder.Receiver{{PkScript: p2wpkh(0xdd), Amount: 1_000_000}},
			base:      5_000, batchID: 3, height: 880_020, hb: 880_022,
		},
	}

	for _, g := range golden {
		s, ok := specs[g.Name]
		require.True(t, ok, g.Name)

		bridge, fee := referenceScripts(t, s.n)

		p := txbuilder.BatchParams{
			BatchID: s.batchID, Height: s.height, SigningHeight: s.hb, BaseFeeRate: s.base,
			IncrementalRelayFee: 100, Receivers: s.receivers, Bridge: bridge, Fee: fee,
			MaxFeeUtxoCount: len(s.feeIns),
		}

		for range s.receivers {
			p.FeeReceivers = append(p.FeeReceivers, 1_000)
		}

		for j, v := range s.bridgeIns {
			p.BridgingUtxos = append(p.BridgingUtxos, referenceUtxo(t, g.Name+"/bridge/", j, uint32(j), v))
		}

		for j, v := range s.feeIns {
			p.FeeUtxos = append(p.FeeUtxos, referenceUtxo(t, g.Name+"/fee/", j, 0, v))
		}

		batch := mustBuild(t, p)

		require.Equal(t, g.BatchTxid, batch.Tx.TxHash().String(), g.Name)
		require.Equal(t, g.CancelTxid, batch.Cancel.TxHash().String(), g.Name)
		require.Equal(t, g.RecordHex, hex.EncodeToString(encoded(t, batch)), g.Name)
	}
}

func referenceScripts(t *testing.T, n int) (bridge, fee *wallet.MultiATaprootScript) {
	t.Helper()

	bridgeKeys := make([]wallet.XOnlyPubKey, 0, n)
	feeKeys := make([]wallet.XOnlyPubKey, 0, n)

	for i := range n {
		bridgeKeys = append(bridgeKeys, keyOf(t, "skyline/btc/test-vector/n%d/payment/%d", n, i))
		feeKeys = append(feeKeys, keyOf(t, "skyline/btc/test-vector/n%d/fee/%d", n, i))
	}

	var err error

	bridge, err = wallet.NewBridgeMultiATaprootScript(bridgeKeys)
	require.NoError(t, err)

	fee, err = wallet.NewBridgeMultiATaprootScript(feeKeys)
	require.NoError(t, err)

	return bridge, fee
}

// TestBuildBatchAtTheInputCapWithManyOutputs: from 253 outputs the output count takes three
// bytes, and the input cap must budget for it, or a batch at the cap can exceed 10,000 vB. Each
// P2SH receiver (32 vB) in place of a P2WPKH one (31 vB) moves the cap's slack by 4 WU, so
// the sweep reaches every residue and every batch is filled to its cap.
func TestBuildBatchAtTheInputCapWithManyOutputs(t *testing.T) {
	t.Parallel()

	const receivers = 250 // plus the two changes, the anchor and the tag: 254 outputs

	for _, n := range []int{4, 7} {
		_, bridge, fee := testValidators(t, n)

		var atCap int

		for sh := range 60 {
			for extra := int64(0); ; extra += 20_000 {
				p := payoutParams(t)
				p.Bridge, p.Fee = bridge, fee
				p.FeeReceivers = nil
				p.BridgingUtxos = testUtxos("bridge", 80, 20_000)
				p.FeeUtxos = testUtxos("fee", 1, 500_000_000)
				p.BaseFeeRate = 1_000
				p.Receivers = nil

				for i := range receivers {
					script := p2wpkh(0)

					switch {
					case i < 12: // a coarse offset of 12 x 12 vB brings the cap in reach of the sweep
						script = p2wsh(0)
					case i < 12+sh:
						script = p2sh(0)
					}

					script[4], script[5] = byte(i>>8), byte(i)
					p.Receivers = append(p.Receivers, txbuilder.Receiver{PkScript: script, Amount: 560})
				}

				p.Receivers[0].Amount += extra + 10_000 // leaves 10,000 sat of bridging change, so the output count is real

				batch, err := txbuilder.BuildBatch(p)
				if err != nil {
					require.ErrorIs(t, err, txbuilder.ErrTooManyInputs, "n=%d sh=%d: %v", n, sh, err)

					atCap++

					break
				}

				require.NoError(t, batch.Validate(), "n=%d sh=%d extra=%d", n, sh, extra)

				vsize, cancelVSize, err := batch.SignedVSize()
				require.NoError(t, err)
				require.LessOrEqual(t, vsize, 10_000, "n=%d sh=%d extra=%d", n, sh, extra)
				require.LessOrEqual(t, cancelVSize, 10_000)
			}
		}

		require.Positive(t, atCap, "n=%d", n)
	}
}
