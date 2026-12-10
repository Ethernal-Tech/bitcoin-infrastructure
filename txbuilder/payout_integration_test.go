//go:build integration

package txbuilder_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/testutil/regtest"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
)

// stuckNodeArgs make the node's miner skip transactions below 5 sat/vB, so a batch built at the
// minimum rate stays in the mempool however many blocks are mined, the way a batch is stuck
// when fees rise after it was signed.
var stuckNodeArgs = []string{"-blockmintxfee=0.00005"}

type regtestFixture struct {
	node    *regtest.Node
	wallets []*wallet.Wallet
	bridge  *wallet.MultiATaprootScript
	fee     *wallet.MultiATaprootScript
}

func newRegtestFixture(t *testing.T, node *regtest.Node, validators int) *regtestFixture {
	t.Helper()

	wallets, bridge, fee := testValidators(t, validators)

	// the test wallet needs coins of its own to fund the scripts and the relayer
	node.Fund(t, node.NewAddress(t), 50_000_000)

	return &regtestFixture{node: node, wallets: wallets, bridge: bridge, fee: fee}
}

// fundOutputs pays one output per value to the script in a single transaction, mines it and
// returns the new UTXOs in output order.
func (f *regtestFixture) fundOutputs(
	t *testing.T, script *wallet.MultiATaprootScript, values ...int64,
) []provider.Utxo {
	t.Helper()

	// bitcoind refuses several outputs to one address in createrawtransaction, so the funding
	// transaction is assembled here and the wallet only adds inputs and change
	draft := wire.NewMsgTx(2)
	for _, v := range values {
		draft.AddTxOut(wire.NewTxOut(v, script.PkScript()))
	}

	var funded struct {
		Hex string `json:"hex"`
	}

	// the draft has no inputs, so it is read as a transaction without witnesses (iswitness false)
	f.node.WalletCall(t, "fundrawtransaction", &funded, txHex(t, draft),
		map[string]any{"changePosition": len(values)}, false)

	var signed struct {
		Hex      string `json:"hex"`
		Complete bool   `json:"complete"`
	}

	f.node.WalletCall(t, "signrawtransactionwithwallet", &signed, funded.Hex)
	require.True(t, signed.Complete)

	var txid string

	f.node.WalletCall(t, "sendrawtransaction", &txid, signed.Hex)
	f.node.Mine(t, 1)

	tx := decodeTx(t, signed.Hex)
	hash := tx.TxHash()

	var utxos []provider.Utxo

	for i, out := range tx.TxOut {
		if bytes.Equal(out.PkScript, script.PkScript()) {
			utxos = append(utxos, provider.Utxo{
				OutPoint: *wire.NewOutPoint(&hash, uint32(i)), Value: out.Value, Confirmed: true,
			})
		}
	}

	require.Len(t, utxos, len(values))

	return utxos
}

func decodeTx(t *testing.T, rawHex string) *wire.MsgTx {
	t.Helper()

	raw, err := hex.DecodeString(rawHex)
	require.NoError(t, err)

	var tx wire.MsgTx

	require.NoError(t, tx.Deserialize(bytes.NewReader(raw)))

	return &tx
}

func txHex(t *testing.T, tx *wire.MsgTx) string {
	t.Helper()

	var buf bytes.Buffer

	require.NoError(t, tx.Serialize(&buf))

	return hex.EncodeToString(buf.Bytes())
}

// signPair has every validator sign the record and assembles b and cancel_b from the witnesses,
// the way the relayer does.
func (f *regtestFixture) signPair(t *testing.T, batch *wallet.Batch) (signed, signedCancel *wire.MsgTx) {
	t.Helper()

	// the validators work from the record
	decoded, err := wallet.DecodeBatch(encoded(t, batch))
	require.NoError(t, err)

	witnesses := make([]*wallet.BitcoinKeyWitness, 0, 2*len(f.wallets))

	for _, w := range f.wallets {
		payment, fee, err := wallet.CreateTxWitness(decoded, w)
		require.NoError(t, err)

		witnesses = append(witnesses, payment, fee)
	}

	signed, err = wallet.AssembleTxWitnesses(decoded, witnesses)
	require.NoError(t, err)

	signedCancel, err = wallet.AssembleCancelWitnesses(decoded, witnesses)
	require.NoError(t, err)

	require.Equal(t, batch.Tx.TxHash(), signed.TxHash())
	require.Equal(t, batch.Cancel.TxHash(), signedCancel.TxHash())

	return signed, signedCancel
}

type acceptResult struct {
	Allowed      bool   `json:"allowed"`
	VSize        int    `json:"vsize"`
	RejectReason string `json:"reject-reason"`
	Fees         struct {
		Base json.Number `json:"base"`
	} `json:"fees"`
}

func (r acceptResult) feeSats(t *testing.T) int64 {
	t.Helper()

	sats, err := regtest.ParseBTC(r.Fees.Base.String())
	require.NoError(t, err)

	return sats
}

// testAccept asks the node whether it would accept the transactions, as a package when there
// are several.
func testAccept(t *testing.T, node *regtest.Node, txs ...*wire.MsgTx) []acceptResult {
	t.Helper()

	raws := make([]string, len(txs))
	for i, tx := range txs {
		raws[i] = txHex(t, tx)
	}

	var results []acceptResult

	node.Call(t, "testmempoolaccept", &results, raws)
	require.Len(t, results, len(txs))

	return results
}

func accept(t *testing.T, node *regtest.Node, tx *wire.MsgTx) acceptResult {
	t.Helper()

	return testAccept(t, node, tx)[0]
}

func send(t *testing.T, node *regtest.Node, tx *wire.MsgTx) string {
	t.Helper()

	var txid string

	node.Call(t, "sendrawtransaction", &txid, txHex(t, tx))
	require.Equal(t, tx.TxHash().String(), txid)

	return txid
}

func inMempool(t *testing.T, node *regtest.Node, tx *wire.MsgTx) bool {
	t.Helper()

	var pool []string

	node.Call(t, "getrawmempool", &pool)

	return contains(pool, tx.TxHash().String())
}

func contains(list []string, item string) bool {
	for _, s := range list {
		if s == item {
			return true
		}
	}

	return false
}

func pkScript(t *testing.T, address string) []byte {
	t.Helper()

	script, err := wallet.PkScriptFromAddress(address, common.NetworkRegtest)
	require.NoError(t, err)

	return script
}

func (f *regtestFixture) batchParams(t *testing.T, bridgeValues []int64, receivers []txbuilder.Receiver) txbuilder.BatchParams {
	t.Helper()

	// funding mines blocks: the heights are read after it
	bridging := f.fundOutputs(t, f.bridge, bridgeValues...)
	fees := f.fundOutputs(t, f.fee, 2_000_000)
	tip := uint32(f.node.BlockCount(t))

	return txbuilder.BatchParams{
		BatchID:       42,
		Height:        tip,
		SigningHeight: tip,
		BaseFeeRate:   1_000, // 1 sat/vB x 1.20 for the batch
		Receivers:     receivers,
		FeeReceivers:  []int64{1_000},
		BridgingUtxos: bridging,
		FeeUtxos:      fees,
		Bridge:        f.bridge,
		Fee:           f.fee,
	}
}

// TestIntegrationBatchSizeAndFeeMatchBitcoind: the size the builder predicts is the size
// Bitcoin Core measures, for b and cancel_b at several validator counts, and the fee the
// builder pays is the fee Core reports. Core also accepts the batch as standard TRUC with the
// anchor, the tag and receivers of every standard class at their dust limit.
func TestIntegrationBatchSizeAndFeeMatchBitcoind(t *testing.T) {
	t.Parallel()

	for _, validators := range []int{4, 7, 10} {
		t.Run(fmt.Sprintf("n=%d", validators), func(t *testing.T) {
			t.Parallel()

			node := regtest.StartLocal(t)
			f := newRegtestFixture(t, node, validators)

			receivers := []txbuilder.Receiver{
				{PkScript: p2pkh(0x11), Amount: 546},
				{PkScript: p2sh(0x22), Amount: 540},
				{PkScript: p2wpkh(0x33), Amount: 294},
				{PkScript: p2wsh(0x44), Amount: 330},
				{PkScript: p2tr(0x55), Amount: 330},
				{PkScript: futureWitness(2, 32), Amount: 330},
				{PkScript: pkScript(t, node.NewAddress(t)), Amount: 150_000},
			}

			p := f.batchParams(t, []int64{100_000, 100_000, 100_000}, receivers)
			// built far enough back that cancel_b is final already, so that Core can measure it
			p.Height -= txbuilder.DefaultCancelAfterBlocks
			p.SigningHeight = p.Height

			batch := mustBuild(t, p)
			require.Len(t, batch.Tx.TxOut, len(receivers)+4)

			signed, signedCancel := f.signPair(t, batch)

			predicted, predictedCancel, err := batch.SignedVSize()
			require.NoError(t, err)

			fee, cancelFee, err := txbuilder.Fees(batch)
			require.NoError(t, err)

			res := accept(t, node, signed)
			require.True(t, res.Allowed, "b: %s", res.RejectReason)
			require.Equal(t, predicted, res.VSize, "vsize of b")
			require.Equal(t, fee, res.feeSats(t), "fee of b")

			// the fee rate is the rate asked for: 1.20 x 1 sat/vB, rounded up
			require.GreaterOrEqual(t, res.feeSats(t)*1000, int64(res.VSize)*1_200)
			require.Less(t, res.feeSats(t)*1000, int64(res.VSize)*1_200+1_000)

			res = accept(t, node, signedCancel)
			require.True(t, res.Allowed, "cancel_b: %s", res.RejectReason)
			require.Equal(t, predictedCancel, res.VSize, "vsize of cancel_b")
			require.Equal(t, cancelFee, res.feeSats(t), "fee of cancel_b")
		})
	}
}

// TestIntegrationDustTableMatchesBitcoind: below the dust limit of the table Core refuses the
// output as dust, at the limit it does not (it refuses the doctored signature instead).
func TestIntegrationDustTableMatchesBitcoind(t *testing.T) {
	t.Parallel()

	node := regtest.StartLocal(t)
	f := newRegtestFixture(t, node, 4)

	p := f.batchParams(t, []int64{100_000}, []txbuilder.Receiver{{PkScript: p2tr(0x55), Amount: 50_000}})
	signed, _ := f.signPair(t, mustBuild(t, p))

	for _, tc := range []struct {
		name   string
		script []byte
		limit  int64
	}{
		{"P2PKH", p2pkh(0x11), 546},
		{"P2SH", p2sh(0x22), 540},
		{"P2WPKH", p2wpkh(0x33), 294},
		{"P2WSH", p2wsh(0x44), 330},
		{"P2TR", p2tr(0x55), 330},
		{"witness v2", futureWitness(2, 32), 330},
		{"witness v1 anchor-sized", futureWitness(1, 2), 240},
	} {
		doctored := signed.Copy()
		doctored.TxOut[0].PkScript = tc.script

		// the value of the receiver was 50,000: the sum stays below the inputs, only the dust
		// rule and the signature can object, and the policy checks come before the signatures
		doctored.TxOut[0].Value = tc.limit - 1
		res := accept(t, node, doctored)
		require.False(t, res.Allowed, tc.name)
		require.Equal(t, "dust", res.RejectReason, "%s at %d sat", tc.name, tc.limit-1)

		doctored.TxOut[0].Value = tc.limit
		res = accept(t, node, doctored)
		require.NotEqual(t, "dust", res.RejectReason, "%s at %d sat", tc.name, tc.limit)

		require.Equal(t, tc.limit, txbuilder.DustThreshold(tc.script), tc.name)
		require.NoError(t, txbuilder.ValidateOutput(tc.script, tc.limit), tc.name)
		require.ErrorIs(t, txbuilder.ValidateOutput(tc.script, tc.limit-1), txbuilder.ErrDustOutput, tc.name)
	}

	// a script Core does not relay is refused by the builder's validator too
	doctored := signed.Copy()
	doctored.TxOut[0].PkScript = []byte{0x51, 0x51, 0x93} // OP_1 OP_1 OP_ADD
	res := accept(t, node, doctored)
	require.False(t, res.Allowed)
	require.Equal(t, "scriptpubkey", res.RejectReason)
	require.ErrorIs(t, txbuilder.ValidateOutput(doctored.TxOut[0].PkScript, 100_000), txbuilder.ErrNonStandardScript)

	// every standard class passes Core's standardness check at a comfortable value: the failure
	// is the signature of the doctored transaction, never the output
	for _, script := range [][]byte{p2pkh(1), p2sh(1), p2wpkh(1), p2wsh(1), p2tr(1), futureWitness(3, 20)} {
		doctored := signed.Copy()
		doctored.TxOut[0].PkScript = script
		res := accept(t, node, doctored)
		require.NotContains(t, []string{"dust", "scriptpubkey"}, res.RejectReason)
	}
}

// TestIntegrationTRUCInputCapIsTheLargestBatchBitcoindAccepts fills a batch to the computed cap
// and has Core accept it; one input more is refused by the builder.
func TestIntegrationTRUCInputCapIsTheLargestBatchBitcoindAccepts(t *testing.T) {
	t.Parallel()

	node := regtest.StartLocal(t)
	f := newRegtestFixture(t, node, 4)

	total := txbuilder.MaxInputsPerBatch(4, f.bridge)
	require.Equal(t, 73, total)

	bridgingCap := total - 1
	values := make([]int64, bridgingCap+1)

	for i := range values {
		values[i] = 20_000
	}

	receivers := []txbuilder.Receiver{{PkScript: p2tr(0xbb), Amount: 300_000}, {PkScript: p2tr(0xcc), Amount: 300_000}}
	p := f.batchParams(t, values, receivers)

	// bridgingCap inputs are needed for the payout: (bridgingCap - 1) x 20,000 + 10,000
	need := int64(bridgingCap-1)*20_000 + 10_000
	p.Receivers = []txbuilder.Receiver{
		{PkScript: p2tr(0xbb), Amount: need / 2}, {PkScript: p2tr(0xcc), Amount: need - need/2 - p.FeeReceivers[0]},
	}

	batch := mustBuild(t, p)
	require.Len(t, batch.Tx.TxIn, total)

	signed, signedCancel := f.signPair(t, batch)

	predicted, _, err := batch.SignedVSize()
	require.NoError(t, err)
	require.LessOrEqual(t, predicted, 10_000)

	res := accept(t, node, signed)
	require.True(t, res.Allowed, "b at the cap: %s", res.RejectReason)
	require.Equal(t, predicted, res.VSize)
	require.LessOrEqual(t, res.VSize, 10_000)

	// cancel_b only spends the fee input; it is not final yet, which is the only objection
	res = accept(t, node, signedCancel)
	require.Equal(t, "non-final", res.RejectReason)

	// one more bridging input is over the cap
	p.Receivers[1].Amount += 20_000

	_, err = txbuilder.BuildBatch(p)
	require.ErrorIs(t, err, txbuilder.ErrTooManyInputs)

	// the batch confirms
	send(t, node, signed)
	node.Mine(t, 1)

	var out struct {
		Confirmations int64 `json:"confirmations"`
	}

	node.Call(t, "gettxout", &out, batch.Tx.TxHash().String(), 0)
	require.GreaterOrEqual(t, out.Confirmations, int64(1), "b is confirmed")
}

// TestIntegrationCancelWaitsForItsLockTimeThenReplacesTheBatch: with b stuck in the mempool,
// cancel_b is refused as non-final until block H_b + 6, then replaces b; a relayer boost on
// cancel_b confirms it, and b's bridging inputs stay unspent.
func TestIntegrationCancelWaitsForItsLockTimeThenReplacesTheBatch(t *testing.T) {
	t.Parallel()

	node := regtest.StartLocal(t, stuckNodeArgs...)
	f := newRegtestFixture(t, node, 4)

	p := f.batchParams(t, []int64{300_000, 200_000}, []txbuilder.Receiver{
		{PkScript: pkScript(t, node.NewAddress(t)), Amount: 400_000},
	})
	batch := mustBuild(t, p)
	signed, signedCancel := f.signPair(t, batch)

	lockTime := p.SigningHeight + txbuilder.DefaultCancelAfterBlocks
	require.Equal(t, lockTime, signedCancel.LockTime)

	// nothing stops b: it enters the mempool and stays there, below the miner's fee floor
	require.True(t, accept(t, node, signed).Allowed)

	send(t, node, signed)

	// before the lock time: refused, at every height up to H_b + 5
	for tip := p.SigningHeight; tip < lockTime; tip++ {
		require.EqualValues(t, tip, node.BlockCount(t))

		res := accept(t, node, signedCancel)
		require.False(t, res.Allowed, "tip %d", tip)
		require.Equal(t, "non-final", res.RejectReason, "tip %d", tip)

		node.Mine(t, 1)
		require.True(t, inMempool(t, node, signed), "b is not mined: it pays less than the miner's floor")
	}

	// at tip H_b + 6 a cancel that paid only 1.75 x the base rate would be final, but it pays
	// less than b: Core refuses it as a replacement. This is why the fee has a floor.
	require.EqualValues(t, lockTime, node.BlockCount(t))

	_, cancelVSize, err := batch.SignedVSize()
	require.NoError(t, err)

	naive := *batch
	naive.Cancel = batch.Cancel.Copy()

	_, cancelFee, err := txbuilder.Fees(batch)
	require.NoError(t, err)

	naive.Cancel.TxOut[0].Value += cancelFee - ceilFee(cancelVSize, p.BaseFeeRate, 175)

	_, naiveCancel := f.signPair(t, &naive)

	res := accept(t, node, naiveCancel)
	require.False(t, res.Allowed)
	require.Contains(t, res.RejectReason, "insufficient fee")

	// the pre-signed cancel pays more than b and replaces it
	res = accept(t, node, signedCancel)
	require.True(t, res.Allowed, "cancel_b at its lock time: %s", res.RejectReason)

	send(t, node, signedCancel)

	require.False(t, inMempool(t, node, signed), "b was replaced")
	require.True(t, inMempool(t, node, signedCancel))

	// b can no longer be accepted next to cancel_b: it conflicts and pays less
	require.False(t, accept(t, node, signed).Allowed)

	// the relayer boosts cancel_b through its anchor so that it clears the miner's floor
	parent, err := txbuilder.CancelParent(batch)
	require.NoError(t, err)

	_, child := f.boost(t, parent, txbuilder.ChildParams{MaxFee: testMaxFee, TargetFeeRate: 20_000})
	send(t, node, child)
	node.Mine(t, 1)

	require.False(t, inMempool(t, node, signedCancel))

	var confirmed struct {
		Confirmations int64 `json:"confirmations"`
	}

	node.Call(t, "gettxout", &confirmed, signedCancel.TxHash().String(), 0)
	require.GreaterOrEqual(t, confirmed.Confirmations, int64(1), "cancel_b is confirmed")

	// b's bridging inputs are untouched; its fee input went to cancel_b's change
	for i, g := range batch.Groups {
		var out *json.RawMessage

		in := batch.Tx.TxIn[i].PreviousOutPoint
		node.Call(t, "gettxout", &out, in.Hash.String(), in.Index)

		if g == wallet.GroupBridging {
			require.NotNil(t, out, "bridging input %d is unspent", i)
		} else {
			require.Nil(t, out, "the fee input was spent by cancel_b")
		}
	}

	res = accept(t, node, signed)
	require.False(t, res.Allowed)
	require.Equal(t, "missing-inputs", res.RejectReason)
}

// relayerInput funds a P2TR address of the node's wallet and returns the UTXO as a candidate
// input of a boost: the relayer's own wallet, apart from the bridge's addresses.
func (f *regtestFixture) relayerInput(t *testing.T, sats int64) txbuilder.Input {
	t.Helper()

	address := f.node.NewAddress(t)
	f.node.Fund(t, address, sats)

	var unspent []struct {
		Txid   string      `json:"txid"`
		Vout   uint32      `json:"vout"`
		Amount json.Number `json:"amount"`
	}

	f.node.WalletCall(t, "listunspent", &unspent, 1, 9_999_999, []string{address})
	require.Len(t, unspent, 1)

	value, err := regtest.ParseBTC(unspent[0].Amount.String())
	require.NoError(t, err)
	require.Equal(t, sats, value)

	hash, err := chainhash.NewHashFromStr(unspent[0].Txid)
	require.NoError(t, err)

	return txbuilder.Input{
		Utxo: provider.Utxo{
			OutPoint: *wire.NewOutPoint(hash, unspent[0].Vout), Value: value, Confirmed: true,
		},
		PkScript: pkScript(t, address),
	}
}

// boost builds the CPFP child of the parent from a fresh relayer UTXO and has the node's wallet
// sign it: the anchor needs no signature, only the knowledge of the output it spends.
func (f *regtestFixture) boost(
	t *testing.T, parent *txbuilder.Parent, params txbuilder.ChildParams,
) (*txbuilder.Child, *wire.MsgTx) {
	t.Helper()

	params.Parent = *parent
	if params.MaxFee == 0 {
		params.MaxFee = testMaxFee
	}

	params.ChangeScript = pkScript(t, f.node.NewAddress(t))
	params.Candidates = []txbuilder.Input{f.relayerInput(t, 1_000_000)}

	child, err := txbuilder.BuildChild(params)
	require.NoError(t, err)

	parentHash := parent.Tx.TxHash()
	anchor := child.Prevouts[0]

	prevTxs := []map[string]any{{
		"txid":         parentHash.String(),
		"vout":         child.AnchorIndex,
		"scriptPubKey": hex.EncodeToString(anchor.PkScript),
		"amount":       json.Number(regtest.FormatBTC(anchor.Value)),
	}}

	var signed struct {
		Hex      string `json:"hex"`
		Complete bool   `json:"complete"`
	}

	f.node.WalletCall(t, "signrawtransactionwithwallet", &signed, txHex(t, child.Tx), prevTxs)
	require.True(t, signed.Complete)

	tx := decodeTx(t, signed.Hex)
	require.Equal(t, child.Tx.TxHash(), tx.TxHash(), "signing adds witnesses only")

	return child, tx
}

// TestIntegrationBoostUnsticksAStuckBatch: a batch that pays less than the miner's floor
// is not mined; the relayer's child lifts the package over the floor and both confirm. Core
// measures the child at the size the builder predicted.
func TestIntegrationBoostUnsticksAStuckBatch(t *testing.T) {
	t.Parallel()

	node := regtest.StartLocal(t, stuckNodeArgs...)
	f := newRegtestFixture(t, node, 4)

	p := f.batchParams(t, []int64{300_000}, []txbuilder.Receiver{
		{PkScript: pkScript(t, node.NewAddress(t)), Amount: 200_000},
	})
	batch := mustBuild(t, p)
	signed, _ := f.signPair(t, batch)

	// stuck: accepted, never mined
	send(t, node, signed)
	node.Mine(t, 3)
	require.True(t, inMempool(t, node, signed))

	parent, err := txbuilder.BatchParent(batch)
	require.NoError(t, err)

	const target = 10_000 // sat/kvB

	child, signedChild := f.boost(t, parent, txbuilder.ChildParams{MaxFee: testMaxFee, TargetFeeRate: target})

	// the child spends the anchor of b: Core takes it as a TRUC child
	results := testAccept(t, node, signedChild)
	require.True(t, results[0].Allowed, "child: %s", results[0].RejectReason)
	require.Equal(t, child.VSize, results[0].VSize, "the child has exactly the predicted size")
	require.Equal(t, child.Fee, results[0].feeSats(t))

	// the package reaches the target feerate
	require.GreaterOrEqual(t, (parent.Fee+child.Fee)*1_000, int64(target)*int64(parent.VSize+child.VSize))
	require.Less(t, (parent.Fee+child.Fee)*1_000, int64(target)*int64(parent.VSize+child.VSize)+1_000)

	pkg, err := txbuilder.NewPackage(signed, signedChild)
	require.NoError(t, err)
	require.Len(t, pkg.Txs(), 2)

	send(t, node, signedChild)
	node.Mine(t, 1)

	for _, tx := range pkg.Txs() {
		var confirmed struct {
			Confirmations int64 `json:"confirmations"`
		}

		node.WalletCall(t, "gettransaction", &confirmed, tx.TxHash().String())
		require.GreaterOrEqual(t, confirmed.Confirmations, int64(1), tx.TxHash().String())
	}
}

// TestIntegrationBoostSubmitsWithItsParentAsAPackage: the parent is not in the mempool yet; both
// go through submitpackage.
func TestIntegrationBoostSubmitsWithItsParentAsAPackage(t *testing.T) {
	t.Parallel()

	node := regtest.StartLocal(t, stuckNodeArgs...)
	f := newRegtestFixture(t, node, 4)

	p := f.batchParams(t, []int64{300_000}, []txbuilder.Receiver{
		{PkScript: pkScript(t, node.NewAddress(t)), Amount: 200_000},
	})
	batch := mustBuild(t, p)
	signed, _ := f.signPair(t, batch)

	parent, err := txbuilder.BatchParent(batch)
	require.NoError(t, err)

	child, signedChild := f.boost(t, parent, txbuilder.ChildParams{MaxFee: testMaxFee, TargetFeeRate: 10_000})

	pkg, err := txbuilder.NewPackage(signed, signedChild)
	require.NoError(t, err)

	// as a package the pair is judged together: tested and submitted
	results := testAccept(t, node, pkg.Txs()...)
	require.True(t, results[0].Allowed, "parent: %s", results[0].RejectReason)
	require.True(t, results[1].Allowed, "child: %s", results[1].RejectReason)
	require.Equal(t, parent.VSize, results[0].VSize)
	require.Equal(t, child.VSize, results[1].VSize)

	var submitted struct {
		PackageMsg string `json:"package_msg"`
	}

	node.Call(t, "submitpackage", &submitted, []string{txHex(t, pkg.Parent), txHex(t, pkg.Child)})
	require.Equal(t, "success", submitted.PackageMsg)

	node.Mine(t, 1)

	require.False(t, inMempool(t, node, signed))
	require.False(t, inMempool(t, node, signedChild))
}

// TestIntegrationBoostEvictsAReceiversPinChild: a receiver attaches a low-fee child of its own to
// its payout. TRUC allows one child, so the relayer's boost replaces it (sibling eviction) by
// paying the sibling's fee and the incremental fee.
func TestIntegrationBoostEvictsAReceiversPinChild(t *testing.T) {
	t.Parallel()

	node := regtest.StartLocal(t, stuckNodeArgs...)
	f := newRegtestFixture(t, node, 4)

	receiverAddress := node.NewAddress(t)
	p := f.batchParams(t, []int64{300_000}, []txbuilder.Receiver{
		{PkScript: pkScript(t, receiverAddress), Amount: 200_000},
	})
	batch := mustBuild(t, p)
	signed, _ := f.signPair(t, batch)

	send(t, node, signed)

	// the receiver spends its output (index 0, the only receiver) in a TRUC child at 1 sat/vB
	pinFee := int64(200)

	var raw string

	node.WalletCall(t, "createrawtransaction", &raw,
		[]map[string]any{{"txid": signed.TxHash().String(), "vout": 0}},
		[]map[string]json.Number{{node.NewAddress(t): json.Number(regtest.FormatBTC(200_000 - pinFee))}},
		0, true, 3)

	var pin struct {
		Hex      string `json:"hex"`
		Complete bool   `json:"complete"`
	}

	node.WalletCall(t, "signrawtransactionwithwallet", &pin, raw, []map[string]any{{
		"txid": signed.TxHash().String(), "vout": 0,
		"scriptPubKey": hex.EncodeToString(signed.TxOut[0].PkScript),
		"amount":       json.Number(regtest.FormatBTC(signed.TxOut[0].Value)),
	}})
	require.True(t, pin.Complete)

	pinTx := decodeTx(t, pin.Hex)
	send(t, node, pinTx)
	require.True(t, inMempool(t, node, pinTx))

	parent, err := txbuilder.BatchParent(batch)
	require.NoError(t, err)

	child, signedChild := f.boost(t, parent, txbuilder.ChildParams{
		MaxFee: testMaxFee, TargetFeeRate: 10_000, SiblingFee: pinFee, IncrementalRelayFee: 1_000,
	})

	// the boost pays for the target rate and also for the pin it evicts
	require.GreaterOrEqual(t, child.Fee, pinFee+int64(child.VSize))

	send(t, node, signedChild)

	require.False(t, inMempool(t, node, pinTx), "the pin was evicted")
	require.True(t, inMempool(t, node, signedChild))

	node.Mine(t, 1)
	require.False(t, inMempool(t, node, signed))
	require.False(t, inMempool(t, node, signedChild))
}

// pinChild spends output 0 of b (the only receiver, a wallet address) in a TRUC child that pays
// the given fee, and sends it.
func (f *regtestFixture) pinChild(t *testing.T, b *wire.MsgTx, fee int64) *wire.MsgTx {
	t.Helper()

	var raw string

	f.node.WalletCall(t, "createrawtransaction", &raw,
		[]map[string]any{{"txid": b.TxHash().String(), "vout": 0}},
		[]map[string]json.Number{{f.node.NewAddress(t): json.Number(regtest.FormatBTC(b.TxOut[0].Value - fee))}},
		0, true, 3)

	var pin struct {
		Hex      string `json:"hex"`
		Complete bool   `json:"complete"`
	}

	f.node.WalletCall(t, "signrawtransactionwithwallet", &pin, raw, []map[string]any{{
		"txid": b.TxHash().String(), "vout": 0,
		"scriptPubKey": hex.EncodeToString(b.TxOut[0].PkScript),
		"amount":       json.Number(regtest.FormatBTC(b.TxOut[0].Value)),
	}})
	require.True(t, pin.Complete)

	tx := decodeTx(t, pin.Hex)
	send(t, f.node, tx)

	return tx
}

type packageResult struct {
	PackageMsg string   `json:"package_msg"`
	Replaced   []string `json:"replaced-transactions"`
}

// cancelPackage sends cancel_b with the boost that pays for everything cancel_b evicts, as one
// package, and checks that the evicted transactions are exactly the expected ones.
func (f *regtestFixture) cancelPackage(
	t *testing.T, batch *wallet.Batch, signedCancel *wire.MsgTx, replacedFee int64, evicted ...*wire.MsgTx,
) {
	t.Helper()

	parent, err := txbuilder.CancelParent(batch)
	require.NoError(t, err)

	child, signedChild := f.boost(t, parent, txbuilder.ChildParams{
		TargetFeeRate: 20_000, ReplacedFee: replacedFee,
	})
	require.Greater(t, child.Fee, replacedFee-parent.Fee, "the package pays for what it evicts")

	pkg, err := txbuilder.NewPackage(signedCancel, signedChild)
	require.NoError(t, err)

	var result packageResult

	raws := make([]string, 0, 2)
	for _, tx := range pkg.Txs() {
		raws = append(raws, txHex(t, tx))
	}

	f.node.Call(t, "submitpackage", &result, raws)
	require.Equal(t, "success", result.PackageMsg)

	for _, tx := range evicted {
		require.Contains(t, result.Replaced, tx.TxHash().String())
		require.False(t, inMempool(t, f.node, tx), "evicted")
	}

	require.Len(t, result.Replaced, len(evicted))
	require.True(t, inMempool(t, f.node, signedCancel))
	require.True(t, inMempool(t, f.node, signedChild))

	f.node.Mine(t, 1)
	require.False(t, inMempool(t, f.node, signedCancel))
	require.False(t, inMempool(t, f.node, signedChild))
}

// stuckAtLockTime builds b, sends it and mines until cancel_b is final, with b still in the
// mempool because it pays less than the miner's floor.
func (f *regtestFixture) stuckAtLockTime(
	t *testing.T, between func(batch *wallet.Batch, signed *wire.MsgTx),
) (batch *wallet.Batch, signed, signedCancel *wire.MsgTx) {
	t.Helper()

	p := f.batchParams(t, []int64{300_000, 200_000}, []txbuilder.Receiver{
		{PkScript: pkScript(t, f.node.NewAddress(t)), Amount: 400_000},
	})
	batch = mustBuild(t, p)
	signed, signedCancel = f.signPair(t, batch)

	send(t, f.node, signed)
	between(batch, signed)

	lockTime := p.SigningHeight + txbuilder.DefaultCancelAfterBlocks

	for tip := f.node.BlockCount(t); tip < int64(lockTime); tip++ {
		f.node.Mine(t, 1)
	}

	require.True(t, inMempool(t, f.node, signed), "b is still stuck")

	return batch, signed, signedCancel
}

// TestIntegrationCancelReplacesABoostedBatch is the path that keeps funds from being stuck: b
// and the relayer's boost are in the mempool, the cancel's lock time has come, cancel_b alone
// cannot replace them (it pays less than both), and the package of cancel_b and a child that
// pays for everything evicted can.
func TestIntegrationCancelReplacesABoostedBatch(t *testing.T) {
	t.Parallel()

	node := regtest.StartLocal(t, stuckNodeArgs...)
	f := newRegtestFixture(t, node, 4)

	var boost *txbuilder.Child

	var signedBoost *wire.MsgTx

	batch, signed, signedCancel := f.stuckAtLockTime(t, func(batch *wallet.Batch, signed *wire.MsgTx) {
		parent, err := txbuilder.BatchParent(batch)
		require.NoError(t, err)

		// a boost that still leaves the package under the miner's floor
		boost, signedBoost = f.boost(t, parent, txbuilder.ChildParams{TargetFeeRate: 2_000})
		send(t, node, signedBoost)
	})

	res := accept(t, node, signedCancel)
	require.False(t, res.Allowed, "cancel_b alone pays less than b and its boost")
	require.Contains(t, res.RejectReason, "insufficient fee")

	parent, err := txbuilder.BatchParent(batch)
	require.NoError(t, err)

	replaced, err := txbuilder.ReplacedFee(parent.Fee, boost.Fee)
	require.NoError(t, err)

	f.cancelPackage(t, batch, signedCancel, replaced, signed, signedBoost)
}

// TestIntegrationCancelReplacesABatchWithAReceiversPin: a receiver's child (paying well) sits on
// b, so no boost fits; the package evicts b and the pin.
func TestIntegrationCancelReplacesABatchWithAReceiversPin(t *testing.T) {
	t.Parallel()

	node := regtest.StartLocal(t, stuckNodeArgs...)
	f := newRegtestFixture(t, node, 4)

	const pinFee = 1_500

	var pin *wire.MsgTx

	batch, signed, signedCancel := f.stuckAtLockTime(t, func(_ *wallet.Batch, signed *wire.MsgTx) {
		pin = f.pinChild(t, signed, pinFee)
	})

	// b and the pin together stay under the miner's floor of 5 sat/vB
	require.True(t, inMempool(t, node, pin))

	res := accept(t, node, signedCancel)
	require.False(t, res.Allowed)
	require.Contains(t, res.RejectReason, "insufficient fee")

	parent, err := txbuilder.BatchParent(batch)
	require.NoError(t, err)

	replaced, err := txbuilder.ReplacedFee(parent.Fee, pinFee)
	require.NoError(t, err)

	f.cancelPackage(t, batch, signedCancel, replaced, signed, pin)
}

// TestIntegrationFeeFloorIsAcceptedByBitcoind: a base rate whose batch rate is under the relay
// minimum still gives transactions Core relays, at the floor of 1 sat/vB.
func TestIntegrationFeeFloorIsAcceptedByBitcoind(t *testing.T) {
	t.Parallel()

	node := regtest.StartLocal(t)
	f := newRegtestFixture(t, node, 4)

	p := f.batchParams(t, []int64{100_000}, []txbuilder.Receiver{{PkScript: p2tr(0x55), Amount: 50_000}})
	p.BaseFeeRate = 500
	p.Height -= txbuilder.DefaultCancelAfterBlocks
	p.SigningHeight = p.Height

	batch := mustBuild(t, p)
	signed, signedCancel := f.signPair(t, batch)

	res := accept(t, node, signed)
	require.True(t, res.Allowed, "b: %s", res.RejectReason)
	require.Equal(t, int64(res.VSize), res.feeSats(t), "1 sat/vB")

	res = accept(t, node, signedCancel)
	require.True(t, res.Allowed, "cancel_b: %s", res.RejectReason)
}
