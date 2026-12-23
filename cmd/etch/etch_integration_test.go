//go:build integration

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	indexerbbolt "github.com/Ethernal-Tech/bitcoin-infrastructure/indexer/db/bbolt"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/runes"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/sendtx"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/testutil/regtest"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
)

const supply = 21_000_000

type bridgeEnv struct {
	node        *regtest.Node
	client      *provider.BitcoindClient
	db          *indexerbbolt.BBoltDatabase
	validators  []*wallet.Wallet
	bridge, fee *wallet.MultiATaprootScript
	bridgeAddr  string
	feeAddr     string
	id          runes.RuneID
	ordDir      string
}

func newBridgeEnv(t *testing.T) *bridgeEnv {
	t.Helper()

	e := &bridgeEnv{node: regtest.StartLocal(t), ordDir: t.TempDir()}

	var (
		err       error
		keys      [2][]wallet.XOnlyPubKey
		addresses [2]string
		scripts   [2]*wallet.MultiATaprootScript
	)

	for range 4 {
		w, err := wallet.GenerateWallet()
		require.NoError(t, err)

		e.validators = append(e.validators, w)
		keys[0] = append(keys[0], w.MultiSig.PublicKey())
		keys[1] = append(keys[1], w.Fee.PublicKey())
	}

	for i := range scripts {
		scripts[i], err = wallet.NewBridgeMultiATaprootScript(keys[i])
		require.NoError(t, err)

		addresses[i], err = scripts[i].Address(common.NetworkRegtest)
		require.NoError(t, err)
	}

	e.bridge, e.fee, e.bridgeAddr, e.feeAddr = scripts[0], scripts[1], addresses[0], addresses[1]

	e.client, err = provider.NewBitcoindClient(e.nodeConfig())
	require.NoError(t, err)

	return e
}

func (e *bridgeEnv) nodeConfig() provider.BitcoindConfig {
	return provider.BitcoindConfig{
		Network: common.NetworkRegtest, URL: e.node.RPCURL, User: e.node.RPCUser, Password: e.node.RPCPassword,
	}
}

func (e *bridgeEnv) userAddress(t *testing.T) string {
	t.Helper()

	var addr string

	e.node.WalletCall(t, "getnewaddress", &addr, "", "bech32m")

	return addr
}

// signAndMine has the wallet of the node sign the PSBT, sends the transaction and mines it.
func (e *bridgeEnv) signAndMine(t *testing.T, unsigned string) *wire.MsgTx {
	t.Helper()

	var processed struct {
		PSBT string `json:"psbt"`
	}

	e.node.WalletCall(t, "walletprocesspsbt", &processed, unsigned, true, "DEFAULT", true, false)

	packet, err := psbt.NewFromRawBytes(bytes.NewReader([]byte(processed.PSBT)), true)
	require.NoError(t, err)
	require.NoError(t, psbt.MaybeFinalizeAll(packet))

	tx, err := psbt.Extract(packet)
	require.NoError(t, err)

	_, err = e.client.Broadcast(t.Context(), tx)
	require.NoError(t, err)
	e.node.Mine(t, 1)

	return tx
}

// etch runs the commands of the tool.
func (e *bridgeEnv) etch(t *testing.T) {
	t.Helper()

	dir := t.TempDir()
	configPath, keyPath := filepath.Join(dir, "etch.json"), filepath.Join(dir, "etch.key")

	config, err := json.Marshal(map[string]any{
		"network": "regtest", "name": "APEX•FUSION•TEST", "symbol": "Ⓐ", "divisibility": 8, "premine": "21000000",
		"bridgingAddress": e.bridgeAddr, "bitcoind": map[string]any{
			"url": e.node.RPCURL, "user": e.node.RPCUser, "password": e.node.RPCPassword,
		},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(configPath, config, 0o600))

	command := func(out any, args ...string) error {
		var buf bytes.Buffer

		if err := run(t.Context(), args, &buf); err != nil || out == nil {
			return err
		}

		return json.Unmarshal(buf.Bytes(), out)
	}

	require.NoError(t, command(nil, "key", "-key", keyPath))
	require.ErrorIs(t, command(nil, "key", "-key", keyPath), os.ErrExist, "a key is never overwritten")

	sender := e.userAddress(t)
	excluded := e.node.Fund(t, sender, 2_000_000)
	e.node.Fund(t, sender, 1_000_000)

	var commitment struct {
		PSBT string `json:"psbt"`
	}

	common := []string{"-config", configPath, "-key", keyPath, "-fee-rate", "2"}
	outpoints := excluded + ":0," + excluded + ":1"
	require.NoError(t, command(&commitment, append([]string{"commit", "-sender", sender, "-exclude", outpoints}, common...)...))

	commitTx := e.signAndMine(t, commitment.PSBT)
	require.NotEqual(t, excluded, commitTx.TxIn[0].PreviousOutPoint.Hash.String())

	var report struct {
		TxID          string `json:"txid"`
		Broadcast     bool   `json:"broadcast"`
		Confirmations int64  `json:"commitConfirmations"`
	}

	revealArgs := append([]string{"reveal", "-commit", commitTx.TxHash().String() + ":0"}, common...)
	require.NoError(t, command(&report, revealArgs...))
	require.False(t, report.Broadcast)
	require.EqualValues(t, 1, report.Confirmations)

	var pool []string

	e.node.Call(t, "getrawmempool", &pool)
	require.Empty(t, pool, "a dry run sends nothing")

	wrong := append([]string{"reveal", "-commit", commitTx.TxHash().String() + ":1"}, common...)
	require.ErrorContains(t, command(nil, wrong...), "does not pay the commit address")

	// with -broadcast the tool waits for the confirmations
	done := make(chan error, 1)

	go func() { done <- command(&report, append(revealArgs, "-broadcast", "-poll", "20ms")...) }()

	for range runes.CommitConfirmations - 2 {
		e.node.Mine(t, 1)
	}

	select {
	case err := <-done:
		require.FailNow(t, "the reveal did not wait for the confirmations", "%v", err)
	case <-time.After(300 * time.Millisecond):
	}

	e.node.Mine(t, 1)
	require.NoError(t, <-done)
	require.True(t, report.Broadcast)
	require.EqualValues(t, runes.CommitConfirmations, report.Confirmations)

	e.node.Call(t, "getrawmempool", &pool)
	require.Equal(t, []string{report.TxID}, pool)
	e.node.Mine(t, 1)

	e.id = runes.RuneID{Block: uint64(e.node.BlockCount(t)), Tx: 1}
}

func (e *bridgeEnv) startIndexer(t *testing.T) {
	t.Helper()

	var err error

	e.db, err = indexerbbolt.NewDatabase(filepath.Join(t.TempDir(), "indexer.db"))
	require.NoError(t, err)

	blocks, err := indexer.NewBlockIndexer(indexer.BlockIndexerConfig{
		Network: common.NetworkRegtest, StartHeight: int64(e.id.Block), ConfirmationBlockCount: 1,
		AddressesOfInterest: []string{e.bridgeAddr, e.feeAddr},
		Rune:                &indexer.RuneTrackerConfig{ID: e.id, BridgingAddresses: []string{e.bridgeAddr}},
	}, e.db, nil, hclog.NewNullLogger())
	require.NoError(t, err)

	syncer := indexer.NewBlockSyncer(e.client, blocks,
		indexer.BlockSyncerConfig{PollInterval: 20 * time.Millisecond}, nil, hclog.NewNullLogger())
	require.NoError(t, syncer.Sync())

	t.Cleanup(func() {
		_ = syncer.Close()
		_ = e.db.Close()
	})
}

// requireBridging waits for the tip and checks where the runes are, with ord as well when it is there.
func (e *bridgeEnv) requireBridging(t *testing.T, want uint64) {
	t.Helper()

	tip := e.node.BlockCount(t)

	require.Eventually(t, func() bool {
		point, err := e.db.GetLatestConfirmedPoint()

		return err == nil && point != nil && point.Height == tip
	}, 30*time.Second, 20*time.Millisecond)

	got, err := indexer.GetRuneSupply(e.db, []string{e.bridgeAddr}, tip)
	require.NoError(t, err)
	require.Equal(t, &indexer.RuneSupply{
		Supply: runes.NewUint128(supply), Bridging: runes.NewUint128(want), Circulating: runes.NewUint128(supply - want),
	}, got)

	var ord regtest.OrdBalances
	if !e.node.Ord(t, e.ordDir, &ord, "balances") {
		t.Log("ORD_BINARY is not set: not compared with ord")

		return
	}

	require.Len(t, ord.Runes, 1)

	outpoints, err := e.db.GetRuneOutpoints()
	require.NoError(t, err)

	for _, piles := range ord.Runes {
		require.Len(t, piles, len(outpoints))

		for _, o := range outpoints {
			require.Equal(t, o.Amount.String(), piles[o.Outpoint().String()].Amount.String())
		}
	}
}

func (e *bridgeEnv) utxos(t *testing.T, addr string) (utxos []provider.Utxo, balances map[wire.OutPoint]runes.Uint128) {
	t.Helper()

	list, err := e.db.GetUTXOsByAddress(addr, e.node.BlockCount(t))
	require.NoError(t, err)

	balances = map[wire.OutPoint]runes.Uint128{}

	for _, u := range list {
		op := wire.OutPoint{Hash: u.TxID, Index: u.Vout}
		utxos = append(utxos, provider.Utxo{OutPoint: op, Value: u.Value, Confirmed: true})

		if !u.Runes.IsZero() {
			balances[op] = u.Runes
		}
	}

	return utxos, balances
}

// payOut builds, signs, sends and mines a batch.
func (e *bridgeEnv) payOut(t *testing.T, change func(*txbuilder.BatchParams)) *wire.MsgTx {
	t.Helper()

	tip := uint32(e.node.BlockCount(t))
	params := txbuilder.BatchParams{
		BatchID: 1, Height: tip, SigningHeight: tip, BaseFeeRate: 1_000, FeeReceivers: []int64{1_000},
		Bridge: e.bridge, Fee: e.fee, Runes: &txbuilder.RunesParams{ID: e.id},
	}
	params.BridgingUtxos, params.Runes.Balances = e.utxos(t, e.bridgeAddr)
	params.FeeUtxos, _ = e.utxos(t, e.feeAddr)
	change(&params)

	batch, err := txbuilder.BuildBatch(params)
	require.NoError(t, err)

	witnesses := make([]*wallet.BitcoinKeyWitness, 0, 2*len(e.validators))

	for _, w := range e.validators {
		payment, fee, err := wallet.CreateTxWitness(batch, w)
		require.NoError(t, err)

		witnesses = append(witnesses, payment, fee)
	}

	signed, err := wallet.AssembleTxWitnesses(batch, witnesses)
	require.NoError(t, err)

	results, err := e.client.TestMempoolAccept(t.Context(), signed)
	require.NoError(t, err)
	require.True(t, results[0].Allowed, "%+v", results)

	_, err = e.client.Broadcast(t.Context(), signed)
	require.NoError(t, err)
	e.node.Mine(t, 1)

	return signed
}

// AD-1269: the rune is etched with the tool, paid out in a mixed batch and returned by the user, on
// Bitcoin Core with its relay rules. A deposit of bitcoin from the same address keeps the user's runes.
func TestIntegrationEtchPayoutReturn(t *testing.T) {
	t.Parallel()

	e := newBridgeEnv(t)
	e.etch(t)
	e.startIndexer(t)
	e.requireBridging(t, supply)

	e.node.Fund(t, e.bridgeAddr, 500_000)
	e.node.Fund(t, e.feeAddr, 500_000)
	e.requireBridging(t, supply)

	user := e.userAddress(t)
	userScript, err := wallet.PkScriptFromAddress(user, common.NetworkRegtest)
	require.NoError(t, err)

	plainScript, err := wallet.PkScriptFromAddress(e.userAddress(t), common.NetworkRegtest)
	require.NoError(t, err)

	// a mixed batch: bitcoin to one receiver, runes to another
	payout := e.payOut(t, func(p *txbuilder.BatchParams) {
		p.Receivers = []txbuilder.Receiver{{PkScript: plainScript, Amount: 20_000}}
		p.Runes.Receivers = []txbuilder.RuneReceiver{{PkScript: userScript, Amount: runes.NewUint128(5_000)}}
	})
	e.requireBridging(t, supply-5_000)

	// a batch with bitcoin only leaves the runes alone
	e.payOut(t, func(p *txbuilder.BatchParams) {
		p.Receivers = []txbuilder.Receiver{{PkScript: plainScript, Amount: 30_000}}
	})
	e.requireBridging(t, supply-5_000)

	userRunes := wire.OutPoint{Hash: payout.TxHash(), Index: 1}
	require.Equal(t, userScript, payout.TxOut[userRunes.Index].PkScript)
	e.node.Fund(t, user, 100_000)

	receiver := sendtx.Receiver{Encoding: sendtx.EncodingEVM, Bytes: bytes.Repeat([]byte{7}, 20)}
	request := sendtx.BridgingTxDto{
		Network: common.NetworkRegtest, SenderAddr: user, BridgeAddr: e.bridgeAddr, DstChainID: 3, Receiver: receiver,
		BridgingFee: 1_000, FeeRate: 2,
	}

	// the user returns a part of the runes
	back, err := sendtx.CreateRunesBridgingTx(t.Context(), e.client, sendtx.RunesBridgingTxDto{
		BridgingTxDto: request, RuneID: e.id, RuneAmount: runes.NewUint128(2_000),
		RuneUtxos: map[wire.OutPoint]runes.Balances{userRunes: {e.id: runes.NewUint128(5_000)}},
	})
	require.NoError(t, err)

	unsigned, err := back.Base64()
	require.NoError(t, err)

	returned := e.signAndMine(t, unsigned)
	e.requireBridging(t, supply-3_000)

	confirmed, err := e.db.GetTx(returned.TxHash())
	require.NoError(t, err)
	require.Equal(t, indexer.RuneOutput{Vout: sendtx.BridgeOutputIndex, Amount: runes.NewUint128(2_000)}, confirmed.Runes.Outputs[0])

	// the user deposits bitcoin and keeps the other runes
	request.Amount = 10_000
	request.ExcludedUtxos = []wire.OutPoint{{Hash: returned.TxHash(), Index: sendtx.RunesChangeOutputIndex}}

	deposit, err := sendtx.CreateBridgingTx(t.Context(), e.client, request)
	require.NoError(t, err)

	unsigned, err = deposit.Base64()
	require.NoError(t, err)

	e.signAndMine(t, unsigned)
	e.requireBridging(t, supply-3_000)
}
