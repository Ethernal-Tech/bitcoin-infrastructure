//go:build integration

package provider_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/testutil/regtest"
)

const (
	utxoValue = 1_000_000
	childFee  = 5_000
	// trucVersion is the transaction version of TRUC (BIP 431) transactions.
	trucVersion = 3
)

// anchorScript is the pay-to-anchor output script: OP_1 <0x4e73>.
var anchorScript = []byte{0x51, 0x02, 0x4e, 0x73}

func newBitcoindClient(t *testing.T, node *regtest.Node) *provider.BitcoindClient {
	t.Helper()

	client, err := provider.NewBitcoindClient(provider.BitcoindConfig{
		URL:      node.RPCURL,
		User:     node.RPCUser,
		Password: node.RPCPassword,
		Retry:    provider.RetryConfig{RetryCount: 2},
	})
	require.NoError(t, err)

	return client
}

// walletCoin is a confirmed output of the test's wallet.
type walletCoin struct {
	Txid         string      `json:"txid"`
	Vout         uint32      `json:"vout"`
	Address      string      `json:"address"`
	ScriptPubKey string      `json:"scriptPubKey"`
	Amount       json.Number `json:"amount"`
}

func (c walletCoin) sats(t *testing.T) int64 {
	t.Helper()

	sats, err := regtest.ParseBTC(c.Amount.String())
	require.NoError(t, err)

	return sats
}

// newCoin pays utxoValue to a new address of the test's wallet, confirms it and returns the
// output.
func newCoin(t *testing.T, node *regtest.Node) walletCoin {
	t.Helper()

	txid := node.Fund(t, node.NewAddress(t), utxoValue)

	var coins []walletCoin

	node.WalletCall(t, "listunspent", &coins, 1)

	for _, coin := range coins {
		if coin.Txid == txid && coin.sats(t) == utxoValue {
			return coin
		}
	}

	require.FailNow(t, "funding output not found in the wallet", txid)

	return walletCoin{}
}

func (c walletCoin) outPoint(t *testing.T) *wire.OutPoint {
	t.Helper()

	hash, err := chainhash.NewHashFromStr(c.Txid)
	require.NoError(t, err)

	return wire.NewOutPoint(hash, c.Vout)
}

func decodeHex(t *testing.T, s string) []byte {
	t.Helper()

	raw, err := hex.DecodeString(s)
	require.NoError(t, err)

	return raw
}

func txFromHex(t *testing.T, s string) *wire.MsgTx {
	t.Helper()

	tx := &wire.MsgTx{}
	require.NoError(t, tx.Deserialize(bytes.NewReader(decodeHex(t, s))))

	return tx
}

func txHex(t *testing.T, tx *wire.MsgTx) string {
	t.Helper()

	var buf bytes.Buffer
	require.NoError(t, tx.Serialize(&buf))

	return hex.EncodeToString(buf.Bytes())
}

// signWithWallet has the node's wallet sign the inputs it owns; prevtxs describes outputs of
// transactions that are not confirmed yet. An input the wallet does not own (the anchor) is left
// as it is.
func signWithWallet(t *testing.T, node *regtest.Node, tx *wire.MsgTx, prevtxs []map[string]any) *wire.MsgTx {
	t.Helper()

	var signed struct {
		Hex string `json:"hex"`
	}

	node.WalletCall(t, "signrawtransactionwithwallet", &signed, txHex(t, tx), prevtxs)

	return txFromHex(t, signed.Hex)
}

// transfer returns a signed transaction that spends coin to a new address of the wallet, paying
// the fee.
func transfer(t *testing.T, node *regtest.Node, coin walletCoin, fee int64) *wire.MsgTx {
	t.Helper()

	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(coin.outPoint(t), nil, nil))
	tx.AddTxOut(wire.NewTxOut(coin.sats(t)-fee, decodeHex(t, scriptOf(t, node, node.NewAddress(t)))))

	return signWithWallet(t, node, tx, nil)
}

// scriptOf returns the hex scriptPubKey of an address of the wallet.
func scriptOf(t *testing.T, node *regtest.Node, address string) string {
	t.Helper()

	var info struct {
		ScriptPubKey string `json:"scriptPubKey"`
	}

	node.WalletCall(t, "getaddressinfo", &info, address)

	return info.ScriptPubKey
}

// trucPairSpec describes a TRUC parent with a pay-to-anchor output and its child.
type trucPairSpec struct {
	// parentFee and anchorValue are in satoshis. A parent that pays no fee may carry a
	// zero-value anchor (ephemeral dust); one that pays a fee needs a non-dust anchor.
	parentFee, anchorValue int64
	childVersion           int32
}

// trucPair returns the parent and a child that spends the parent's change and the anchor and
// pays childFee.
func trucPair(t *testing.T, node *regtest.Node, coin walletCoin, spec trucPairSpec) (parent, child *wire.MsgTx) {
	t.Helper()

	changeScript := decodeHex(t, scriptOf(t, node, node.NewAddress(t)))
	changeValue := coin.sats(t) - spec.parentFee - spec.anchorValue

	parent = wire.NewMsgTx(trucVersion)
	parent.AddTxIn(wire.NewTxIn(coin.outPoint(t), nil, nil))
	parent.AddTxOut(wire.NewTxOut(changeValue, changeScript))
	parent.AddTxOut(wire.NewTxOut(spec.anchorValue, anchorScript))
	parent = signWithWallet(t, node, parent, nil)

	parentHash := parent.TxHash()

	child = wire.NewMsgTx(spec.childVersion)
	child.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&parentHash, 0), nil, nil))
	child.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&parentHash, 1), nil, nil))
	child.AddTxOut(wire.NewTxOut(changeValue+spec.anchorValue-childFee, decodeHex(t, scriptOf(t, node, node.NewAddress(t)))))

	// The wallet does not know the parent yet, and signs only the input it owns; the anchor
	// input stays as it is, an empty witness being all it takes to spend it.
	return parent, signWithWallet(t, node, child, []map[string]any{
		{
			"txid": parentHash.String(), "vout": 0,
			"scriptPubKey": hex.EncodeToString(changeScript), "amount": json.Number(regtest.FormatBTC(changeValue)),
		},
		{
			"txid": parentHash.String(), "vout": 1,
			"scriptPubKey": hex.EncodeToString(anchorScript), "amount": json.Number(regtest.FormatBTC(spec.anchorValue)),
		},
	})
}

func hasTxIndex(t *testing.T, node *regtest.Node) bool {
	t.Helper()

	var info map[string]json.RawMessage

	node.Call(t, "getindexinfo", &info)

	_, ok := info["txindex"]

	return ok
}

// TestIntegrationBitcoindIndexerCalls runs getblockhash, getblockheader, getbestblockhash and
// getblock with verbosity 3, and checks that the prevouts come back.
func TestIntegrationBitcoindIndexerCalls(t *testing.T) {
	node := regtest.Start(t)
	client := newBitcoindClient(t, node)
	ctx := context.Background()

	// A block with a payment: the coinbase plus one transaction that spends a funder coin.
	node.Fund(t, node.NewAddress(t), utxoValue)

	best, err := client.GetBestBlockHash(ctx)
	require.NoError(t, err)

	height := node.BlockCount(t)

	hashAtHeight, err := client.GetBlockHash(ctx, height)
	require.NoError(t, err)
	require.Equal(t, best, hashAtHeight)

	_, err = client.GetBlockHash(ctx, height+1000)
	require.ErrorIs(t, err, provider.ErrNotFound)

	header, err := client.GetBlockHeader(ctx, best)
	require.NoError(t, err)
	require.Equal(t, best, header.Hash)
	require.Equal(t, height, header.Height)
	require.EqualValues(t, 1, header.Confirmations)
	require.Nil(t, header.NextHash)
	require.NotNil(t, header.PrevHash)
	require.EqualValues(t, 2, header.TxCount)

	parent, err := client.GetBlockHeader(ctx, *header.PrevHash)
	require.NoError(t, err)
	require.NotNil(t, parent.NextHash)
	require.Equal(t, best, *parent.NextHash)

	block, err := client.GetBlock(ctx, best)
	require.NoError(t, err)
	require.Equal(t, header, block.BlockHeader)
	require.Len(t, block.Txs, 2)

	coinbase := block.Txs[0]
	require.True(t, coinbase.Coinbase)
	require.Nil(t, coinbase.Prevouts)
	require.Zero(t, coinbase.Fee)

	payment := block.Txs[1]
	require.False(t, payment.Coinbase)
	require.Len(t, payment.Prevouts, len(payment.Tx.TxIn))
	require.Equal(t, payment.Tx.TxHash(), payment.Txid)

	// fee = what the prevouts hold minus what the outputs take: the prevouts are the real ones.
	var in, out int64

	for _, prevout := range payment.Prevouts {
		require.NotEmpty(t, prevout.PkScript)

		in += prevout.Value
	}

	for _, txOut := range payment.Tx.TxOut {
		out += txOut.Value
	}

	require.Positive(t, payment.Fee)
	require.Equal(t, in-out, payment.Fee)

	// A hash the node does not know.
	_, err = client.GetBlock(ctx, chainhash.Hash{0xde, 0xad})
	require.ErrorIs(t, err, provider.ErrNotFound)

	_, err = client.GetBlockHeader(ctx, chainhash.Hash{0xde, 0xad})
	require.ErrorIs(t, err, provider.ErrNotFound)
}

// TestIntegrationBitcoindBroadcastAndMempool covers sendrawtransaction with its typed errors,
// testmempoolaccept, getmempoolentry and getrawmempool.
func TestIntegrationBitcoindBroadcastAndMempool(t *testing.T) {
	node := regtest.Start(t)
	client := newBitcoindClient(t, node)
	ctx := context.Background()

	coin := newCoin(t, node)
	tx := transfer(t, node, coin, 2_000)
	txid := tx.TxHash()

	// testmempoolaccept says yes before the broadcast.
	results, err := client.TestMempoolAccept(ctx, tx)
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.True(t, results[0].Allowed)
	require.NoError(t, results[0].Err())
	require.Equal(t, txid, results[0].Txid)
	require.EqualValues(t, 2_000, results[0].Fee)
	require.Positive(t, results[0].VSize)
	require.Positive(t, results[0].EffectiveFeeRate)

	// Nothing in the mempool yet.
	_, err = client.GetMempoolEntry(ctx, txid)
	require.ErrorIs(t, err, provider.ErrNotFound)

	got, err := client.Broadcast(ctx, tx)
	require.NoError(t, err)
	require.Equal(t, txid, got)

	// bitcoind answers a transaction it already has in its mempool with its txid, not an error.
	got, err = client.Broadcast(ctx, tx)
	require.NoError(t, err)
	require.Equal(t, txid, got)

	// testmempoolaccept reports it as already known.
	results, err = client.TestMempoolAccept(ctx, tx)
	require.NoError(t, err)
	require.False(t, results[0].Allowed)
	require.ErrorIs(t, results[0].Err(), provider.ErrAlreadyKnown)
	require.ErrorIs(t, results[0].Err(), provider.ErrRejected)

	entry, err := client.GetMempoolEntry(ctx, txid)
	require.NoError(t, err)
	require.EqualValues(t, 2_000, entry.BaseFee)
	require.EqualValues(t, 2_000, entry.ModifiedFee)
	require.Positive(t, entry.VSize)
	require.Positive(t, entry.Weight)
	require.EqualValues(t, 1, entry.AncestorCount)
	require.Empty(t, entry.Depends)

	mempool, err := client.GetRawMempool(ctx)
	require.NoError(t, err)
	require.Contains(t, mempool, txid)

	// Once it is in a block, sending it again reports that its outputs are in the UTXO set.
	node.Mine(t, 1)

	_, err = client.Broadcast(ctx, tx)
	require.ErrorIs(t, err, provider.ErrAlreadyInChain)

	_, err = client.GetMempoolEntry(ctx, txid)
	require.ErrorIs(t, err, provider.ErrNotFound)

	// A transaction that spends an output that does not exist.
	ghost := wire.NewMsgTx(2)
	ghost.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&chainhash.Hash{0xaa}, 0), nil, [][]byte{make([]byte, 64)}))
	ghost.AddTxOut(wire.NewTxOut(10_000, tx.TxOut[0].PkScript))

	_, err = client.Broadcast(ctx, ghost)
	require.ErrorIs(t, err, provider.ErrMissingInputs)

	results, err = client.TestMempoolAccept(ctx, ghost)
	require.NoError(t, err)
	require.False(t, results[0].Allowed)
	require.ErrorIs(t, results[0].Err(), provider.ErrMissingInputs)
}

// TestIntegrationBitcoindSubmitPackageTRUC submits a TRUC (v3) parent that pays no fee and has a
// zero-value pay-to-anchor output together with a child that pays for both, with submitpackage.
func TestIntegrationBitcoindSubmitPackageTRUC(t *testing.T) {
	node := regtest.Start(t)
	client := newBitcoindClient(t, node)
	ctx := context.Background()

	parent, child := trucPair(t, node, newCoin(t, node), trucPairSpec{childVersion: trucVersion})
	parentID, childID := parent.TxHash(), child.TxHash()

	// The parent pays no fee and its anchor is ephemeral dust: alone it cannot enter the mempool.
	alone, err := client.TestMempoolAccept(ctx, parent)
	require.NoError(t, err)
	require.False(t, alone[0].Allowed)
	require.ErrorIs(t, alone[0].Err(), provider.ErrRejected)

	_, err = client.Broadcast(ctx, parent)
	require.Error(t, err)

	// A package whose child is not TRUC breaks the TRUC rules and is refused as a whole.
	badParent, badChild := trucPair(t, node, newCoin(t, node), trucPairSpec{childVersion: 2})

	badResult, err := client.SubmitPackage(ctx, []*wire.MsgTx{badParent, badChild})
	require.ErrorIs(t, err, provider.ErrPackageRejected)
	require.NotNil(t, badResult)
	require.NotEqual(t, "success", badResult.Message)

	_, err = client.GetMempoolEntry(ctx, badParent.TxHash())
	require.ErrorIs(t, err, provider.ErrNotFound)

	result, err := client.SubmitPackage(ctx, []*wire.MsgTx{parent, child})
	require.NoError(t, err)
	require.Equal(t, "success", result.Message)
	require.Len(t, result.Txs, 2)
	require.Equal(t, parentID, result.Txs[0].Txid)
	require.Equal(t, childID, result.Txs[1].Txid)
	require.Empty(t, result.Txs[0].Error)
	require.Empty(t, result.Txs[1].Error)
	require.Zero(t, result.Txs[0].Fee)
	require.EqualValues(t, childFee, result.Txs[1].Fee)
	require.Positive(t, result.Txs[1].EffectiveFeeRate)
	require.Empty(t, result.Replaced)

	parentEntry, err := client.GetMempoolEntry(ctx, parentID)
	require.NoError(t, err)
	require.Zero(t, parentEntry.BaseFee)
	require.Equal(t, []chainhash.Hash{childID}, parentEntry.SpentBy)
	require.EqualValues(t, 2, parentEntry.DescendantCount)

	childEntry, err := client.GetMempoolEntry(ctx, childID)
	require.NoError(t, err)
	require.EqualValues(t, childFee, childEntry.BaseFee)
	require.Equal(t, []chainhash.Hash{parentID}, childEntry.Depends)

	mempool, err := client.GetRawMempool(ctx)
	require.NoError(t, err)
	require.True(t, slices.Contains(mempool, parentID) && slices.Contains(mempool, childID))

	// Submitting the same package again is not an error: the transactions are in the mempool.
	again, err := client.SubmitPackage(ctx, []*wire.MsgTx{parent, child})
	require.NoError(t, err)
	require.Equal(t, "success", again.Message)
}

// TestIntegrationBitcoindTestMempoolAcceptTRUCPackage dry-runs a TRUC parent with a pay-to-anchor
// output and its child with testmempoolaccept. testmempoolaccept does not look at the package
// fee rate, so each transaction has to meet the minimum relay fee on its own here: the parent
// pays a fee and its anchor is above dust.
func TestIntegrationBitcoindTestMempoolAcceptTRUCPackage(t *testing.T) {
	node := regtest.Start(t)
	client := newBitcoindClient(t, node)
	ctx := context.Background()

	const parentFee, anchorValue = 1_000, 1_000

	parent, child := trucPair(t, node, newCoin(t, node),
		trucPairSpec{parentFee: parentFee, anchorValue: anchorValue, childVersion: trucVersion})

	dryRun, err := client.TestMempoolAccept(ctx, parent, child)
	require.NoError(t, err)
	require.Len(t, dryRun, 2)

	for i, res := range dryRun {
		require.True(t, res.Allowed, "tx %d: %s %s", i, res.RejectReason, res.PackageError)
		require.NoError(t, res.Err())
	}

	require.Equal(t, parent.TxHash(), dryRun[0].Txid)
	require.Equal(t, child.TxHash(), dryRun[1].Txid)
	require.EqualValues(t, parentFee, dryRun[0].Fee)
	require.EqualValues(t, childFee, dryRun[1].Fee)
	require.Positive(t, dryRun[0].VSize)

	// The dry run added nothing.
	_, err = client.GetMempoolEntry(ctx, parent.TxHash())
	require.ErrorIs(t, err, provider.ErrNotFound)

	// A package of the child alone has its parent missing.
	missing, err := client.TestMempoolAccept(ctx, child)
	require.NoError(t, err)
	require.False(t, missing[0].Allowed)
	require.ErrorIs(t, missing[0].Err(), provider.ErrMissingInputs)
}

// TestIntegrationBitcoindEstimateSmartFee: a fresh regtest node has no fee history, so
// estimatesmartfee reports "Insufficient data" and the client returns ErrNoFeeEstimate. A node
// that does have an estimate returns it in sat/vB.
func TestIntegrationBitcoindEstimateSmartFee(t *testing.T) {
	node := regtest.Start(t)
	client := newBitcoindClient(t, node)
	ctx := context.Background()

	estimate, err := client.EstimateSmartFee(ctx, 2)
	if err != nil {
		require.ErrorIs(t, err, provider.ErrNoFeeEstimate)
		require.Zero(t, estimate)

		_, err = client.EstimateFeeRate(ctx, 2)
		require.ErrorIs(t, err, provider.ErrNoFeeEstimate)

		return
	}

	require.Positive(t, estimate.FeeRate)
	require.Positive(t, estimate.Blocks)

	var raw struct {
		FeeRate json.Number `json:"feerate"`
	}

	node.Call(t, "estimatesmartfee", &raw, 2)

	sats, err := regtest.ParseBTC(raw.FeeRate.String())
	require.NoError(t, err)
	require.EqualValues(t, sats, estimate.FeeRate.SatPerKvB())
}

// TestIntegrationBitcoindProvider runs the ITxProvider methods against a node.
func TestIntegrationBitcoindProvider(t *testing.T) {
	node := regtest.Start(t)
	client := newBitcoindClient(t, node)
	ctx := context.Background()

	var txProvider provider.ITxProvider = client

	// GetUtxos: scantxoutset sees the confirmed payment.
	address := node.NewAddress(t)
	fundingTxid := node.Fund(t, address, utxoValue)

	utxos, err := txProvider.GetUtxos(ctx, address)
	require.NoError(t, err)
	require.Len(t, utxos, 1)
	require.Equal(t, fundingTxid, utxos[0].OutPoint.Hash.String())
	require.EqualValues(t, utxoValue, utxos[0].Value)
	require.True(t, utxos[0].Confirmed)
	require.Equal(t, node.BlockCount(t), utxos[0].BlockHeight)

	empty, err := txProvider.GetUtxos(ctx, node.NewAddress(t))
	require.NoError(t, err)
	require.Empty(t, empty)

	_, err = txProvider.GetUtxos(ctx, "bcrt1q) or addr(x")
	require.Error(t, err)

	// GetTip.
	tip, err := txProvider.GetTip(ctx)
	require.NoError(t, err)
	require.Equal(t, node.BlockCount(t), tip.Height)

	bestHash, err := client.GetBestBlockHash(ctx)
	require.NoError(t, err)
	require.Equal(t, bestHash, tip.Hash)

	// EstimateFeeRate: an estimate, or ErrNoFeeEstimate on a node without history.
	rate, err := txProvider.EstimateFeeRate(ctx, 6)
	if err != nil {
		require.True(t, errors.Is(err, provider.ErrNoFeeEstimate), "unexpected error: %v", err)
	} else {
		require.Positive(t, rate)
	}

	// Broadcast, GetTx and GetTxStatus along the life of a transaction.
	tx := transfer(t, node, newCoin(t, node), 2_000)
	txid := tx.TxHash()

	status, err := txProvider.GetTxStatus(ctx, txid)
	require.NoError(t, err)
	require.Equal(t, provider.TxStateNotFound, status.State)

	_, err = txProvider.GetTx(ctx, txid)
	require.ErrorIs(t, err, provider.ErrNotFound)

	got, err := txProvider.Broadcast(ctx, tx)
	require.NoError(t, err)
	require.Equal(t, txid, got)

	status, err = txProvider.GetTxStatus(ctx, txid)
	require.NoError(t, err)
	require.Equal(t, provider.TxStateMempool, status.State)

	fetched, err := txProvider.GetTx(ctx, txid)
	require.NoError(t, err)
	require.Equal(t, txid, fetched.TxHash())

	blockHashes := node.Mine(t, 1)

	if hasTxIndex(t, node) {
		status, err = txProvider.GetTxStatus(ctx, txid)
		require.NoError(t, err)
		require.Equal(t, provider.TxStateConfirmed, status.State)
		require.Equal(t, blockHashes[0], status.BlockHash.String())
		require.Equal(t, node.BlockCount(t), status.BlockHeight)
		require.Positive(t, status.BlockTime)

		fetched, err = txProvider.GetTx(ctx, txid)
		require.NoError(t, err)
		require.Equal(t, txid, fetched.TxHash())
	} else {
		// Without -txindex bitcoind cannot find a confirmed transaction by txid, and says so.
		_, err = txProvider.GetTxStatus(ctx, txid)
		require.ErrorIs(t, err, provider.ErrTxIndexRequired)

		_, err = txProvider.GetTx(ctx, txid)
		require.ErrorIs(t, err, provider.ErrTxIndexRequired)
	}
}
