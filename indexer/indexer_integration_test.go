//go:build integration

package indexer_test

import (
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/testutil/regtest"
)

func init() {
	// A real node answers over HTTP: poll it less often than the in-memory fake.
	testPollInterval = 25 * time.Millisecond
}

const confirmations = 6 // the default confirmation depth

// privateNode starts a bitcoind of its own: the reorg tests invalidate blocks, which must not
// be seen by tests that share a node.
func privateNode(t *testing.T, extraArgs ...string) *regtest.Node {
	t.Helper()

	return regtest.StartLocal(t, extraArgs...)
}

func newClient(t *testing.T, node *regtest.Node) *provider.BitcoindClient {
	t.Helper()

	client, err := provider.NewBitcoindClient(provider.BitcoindConfig{
		Network: "regtest",
		URL:     node.RPCURL, User: node.RPCUser, Password: node.RPCPassword,
		Retry: provider.RetryConfig{RetryCount: 2},
	})
	require.NoError(t, err)

	return client
}

func integrationConfig(startHeight int64, addrs ...string) indexer.BlockIndexerConfig {
	cfg := testConfig(addrs...)
	cfg.StartHeight = startHeight
	cfg.ConfirmationBlockCount = confirmations

	return cfg
}

func hashOf(t *testing.T, s string) indexer.Hash {
	t.Helper()

	hash, err := chainhash.NewHashFromStr(s)
	require.NoError(t, err)

	return *hash
}

// replaceFrom invalidates the block at height and everything above it, then mines count empty
// blocks (generateblock without transactions), so the new chain has no transaction of the old.
func replaceFrom(t *testing.T, node *regtest.Node, height int64, count int) {
	t.Helper()

	var hash string

	node.Call(t, "getblockhash", &hash, height)
	node.Call(t, "invalidateblock", nil, hash)

	miner := node.NewAddress(t)

	for range count {
		var res struct {
			Hash string `json:"hash"`
		}

		node.Call(t, "generateblock", &res, miner, []string{})
	}
}

// requireMatchesNode checks that the stored blocks from..to are the node's best chain.
func requireMatchesNode(t *testing.T, node *regtest.Node, db indexer.StorageHandler, from, to int64) {
	t.Helper()

	for height := from; height <= to; height++ {
		var nodeHash string

		node.Call(t, "getblockhash", &nodeHash, height)

		stored, err := db.GetBlockHash(height)
		require.NoError(t, err, "height %d", height)
		require.Equal(t, hashOf(t, nodeHash), stored, "height %d", height)
	}
}

func TestIntegrationReorgs(t *testing.T) {
	t.Parallel()

	// A reorg replaces `depth` blocks, the oldest of which holds the deposit. The deposit has
	// `depth` confirmations at the tip, so it is confirmed from depth == confirmations on.
	for _, depth := range []int{1, confirmations - 1, confirmations, confirmations + 1} {
		t.Run(fmt.Sprintf("depth %d", depth), func(t *testing.T) {
			t.Parallel()

			deep := depth >= confirmations

			t.Run("fatal policy", func(t *testing.T) {
				t.Parallel()

				runReorgScenario(t, depth, indexer.DeepReorgFatal, deep)
			})

			if deep {
				t.Run("revert policy", func(t *testing.T) {
					t.Parallel()

					runReorgScenario(t, depth, indexer.DeepReorgRevert, deep)
				})
			}
		})
	}
}

func runReorgScenario(t *testing.T, depth int, policy indexer.DeepReorgPolicy, deep bool) {
	t.Helper()

	node := privateNode(t)
	node.Mine(t, regtest.CoinbaseMaturity+1)

	addr := node.NewAddress(t)
	cfg := integrationConfig(node.BlockCount(t)+1, addr)
	cfg.DeepReorgPolicy = policy

	h := start(t, newClient(t, node), cfg, dbPath(t))

	node.Mine(t, confirmations+2)
	waitConfirmed(t, h.db, node.BlockCount(t)-confirmations+1)

	// The deposit enters the oldest of the `depth` blocks that are replaced.
	txid := hashOf(t, node.Send(t, addr, 100_000))
	node.Mine(t, depth)

	tip := node.BlockCount(t)
	depositHeight := tip - int64(depth) + 1

	waitConfirmed(t, h.db, tip-confirmations+1)

	if deep {
		require.Equal(t, []indexer.Hash{txid}, outboxTxids(t, h.db), "the deposit is confirmed at depth %d", depth)
	} else {
		require.Empty(t, outboxTxids(t, h.db), "the deposit has %d confirmations", depth)
	}

	replaceFrom(t, node, depositHeight, depth+1)

	newTip := node.BlockCount(t)
	require.Equal(t, tip+1, newTip)

	switch {
	case !deep:
		waitConfirmed(t, h.db, newTip-confirmations+1)
		requireNoFatal(t, h)

		require.Empty(t, outboxTxids(t, h.db), "a deposit of an orphaned block is never offered")
		require.Empty(t, utxoOutpoints(t, h.db, newTip-confirmations+1))

		_, err := h.db.GetTx(txid)
		require.ErrorIs(t, err, indexer.ErrNotFound)

		requireMatchesNode(t, node, h.db, cfg.StartHeight, newTip-confirmations+1)

	case policy == indexer.DeepReorgFatal:
		select {
		case err := <-h.syncer.ErrorCh():
			require.ErrorIs(t, err, indexer.ErrBlockIndexerFatal)
			require.ErrorIs(t, err, indexer.ErrDeepReorg)
		case <-time.After(30 * time.Second):
			require.FailNow(t, "the deep reorg did not stop the indexer")
		}

		// It stopped before touching the confirmed view.
		require.Equal(t, []indexer.Hash{txid}, outboxTxids(t, h.db))

	default:
		waitConfirmed(t, h.db, newTip-confirmations+1)
		requireNoFatal(t, h)

		reverted, err := h.db.GetRevertedTxs()
		require.NoError(t, err)
		require.Len(t, reverted, 1)
		require.Equal(t, txid, reverted[0].TxID)

		require.Empty(t, outboxTxids(t, h.db))
		require.Empty(t, utxoOutpoints(t, h.db, newTip-confirmations+1))
		requireMatchesNode(t, node, h.db, cfg.StartHeight, newTip-confirmations+1)
	}
}

func TestIntegrationReorgedDepositConfirmsOnce(t *testing.T) {
	t.Parallel()

	for _, policy := range []indexer.DeepReorgPolicy{indexer.DeepReorgFatal, indexer.DeepReorgRevert} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()

			node := privateNode(t)
			node.Mine(t, regtest.CoinbaseMaturity+1)

			addr := node.NewAddress(t)
			cfg := integrationConfig(node.BlockCount(t)+1, addr)
			cfg.DeepReorgPolicy = policy

			h := start(t, newClient(t, node), cfg, dbPath(t))

			// The deposit is orphaned within the confirmation depth, but the replacement chain
			// mines it again (it is back in the mempool): it must reach the outbox exactly once.
			txid := hashOf(t, node.Send(t, addr, 100_000))
			node.Mine(t, 2)

			depositHeight := node.BlockCount(t) - 1

			replaceFrom(t, node, depositHeight, 3)
			node.Mine(t, 1) // includes the deposit from the mempool

			node.Mine(t, confirmations+1)
			waitConfirmed(t, h.db, node.BlockCount(t)-confirmations+1)
			requireNoFatal(t, h)

			require.Equal(t, []indexer.Hash{txid}, outboxTxids(t, h.db))

			tx, err := h.db.GetTx(txid)
			require.NoError(t, err)
			require.Equal(t, depositHeight+3, tx.Height)

			var paid int64

			for _, out := range tx.Outputs {
				if out.Address == addr {
					paid = out.Value
				}
			}

			require.EqualValues(t, 100_000, paid)

			utxos := utxoOutpoints(t, h.db, node.BlockCount(t)-confirmations+1)
			require.Len(t, utxos, 1)
		})
	}
}

// walletBalanceAt lists the wallet's unspent outputs at the given addresses as "txid:vout=sats".
func walletUTXOs(t *testing.T, node *regtest.Node, addrs ...string) []string {
	t.Helper()

	var coins []struct {
		Txid    string      `json:"txid"`
		Vout    uint32      `json:"vout"`
		Address string      `json:"address"`
		Amount  json.Number `json:"amount"`
	}

	node.WalletCall(t, "listunspent", &coins, 1)

	var out []string

	for _, c := range coins {
		if !slices.Contains(addrs, c.Address) {
			continue
		}

		sats, err := regtest.ParseBTC(c.Amount.String())
		require.NoError(t, err)

		out = append(out, c.Txid+":"+strconv.FormatUint(uint64(c.Vout), 10)+"="+strconv.FormatInt(sats, 10))
	}

	slices.Sort(out)

	return out
}

func indexerUTXOs(t *testing.T, db indexer.StorageHandler, height int64) []string {
	t.Helper()

	utxos, err := db.GetUTXOs(height)
	require.NoError(t, err)

	out := make([]string, 0, len(utxos))

	for _, u := range utxos {
		out = append(out, fmt.Sprintf("%s:%d=%d", u.TxID, u.Vout, u.Value))
	}

	slices.Sort(out)

	return out
}

// buildActivity pays the addresses and spends from them: deposits, then a spend that consumes
// some of them and sends change back to an address of interest... the wallet picks the coins.
func buildActivity(t *testing.T, node *regtest.Node, addrs []string) {
	t.Helper()

	for round := range 8 {
		node.Fund(t, addrs[round%len(addrs)], int64(200_000+round*10_000))

		if round%3 == 2 {
			// Spends coins of the test wallet (which holds only the funded ones): to a foreign address.
			var txid string

			node.WalletCall(t, "sendtoaddress", &txid, node.NewAddress(t), json.Number("0.0015"))
			node.Mine(t, 1)
		}

		if round%2 == 1 {
			node.Mine(t, 2)
		}
	}
}

func TestIntegrationRestartInTheMiddleOfASync(t *testing.T) {
	t.Parallel()

	node := privateNode(t)
	node.Mine(t, regtest.CoinbaseMaturity+1)

	addrs := []string{node.NewAddress(t), node.NewAddress(t)}
	cfg := integrationConfig(node.BlockCount(t)+1, addrs...)

	buildActivity(t, node, addrs)
	node.Mine(t, confirmations)

	client := newClient(t, node)
	last := node.BlockCount(t) - confirmations + 1

	ref := start(t, client, cfg, dbPath(t))
	waitConfirmed(t, ref.db, last)

	// An indexer that gets through 7 blocks and is then killed.
	path := dbPath(t)

	var crashing *stopAfter

	first := startWith(t, client, cfg, path, func(h indexer.BlockSyncerHandler) indexer.BlockSyncerHandler {
		crashing = &stopAfter{BlockSyncerHandler: h, limit: 7}

		return crashing
	}, nil)

	require.Eventually(t, func() bool { return crashing.count.Load() > 7 }, 30*time.Second, 10*time.Millisecond)

	midway, err := first.db.GetLatestConfirmedPoint()
	require.NoError(t, err)
	require.NotNil(t, midway)
	require.Less(t, midway.Height, last)

	first.stop()

	second := start(t, client, cfg, path)
	waitConfirmed(t, second.db, last)

	requireSameView(t, ref.db, second.db, cfg.StartHeight, last)
	require.Equal(t, outboxTxids(t, ref.db), outboxTxids(t, second.db))
	requireNoFatal(t, second)

	// The view is the node's: same blocks, and the same coins as the wallet that owns the addresses.
	requireMatchesNode(t, node, second.db, cfg.StartHeight, last)
	require.NotEmpty(t, indexerUTXOs(t, second.db, last))
	require.Equal(t, walletUTXOs(t, node, addrs...), indexerUTXOs(t, second.db, last))
}

func TestIntegrationIndexersStartedAtDifferentHeightsAgree(t *testing.T) {
	t.Parallel()

	node := privateNode(t)
	node.Mine(t, regtest.CoinbaseMaturity+1)

	addrs := []string{node.NewAddress(t), node.NewAddress(t)}
	startA := node.BlockCount(t) + 1

	node.Mine(t, 3)

	startB := node.BlockCount(t) + 1 // later, but before the first deposit

	buildActivity(t, node, addrs)
	node.Mine(t, confirmations)

	client := newClient(t, node)
	last := node.BlockCount(t) - confirmations + 1

	a := start(t, client, integrationConfig(startA, addrs...), dbPath(t))
	b := start(t, client, integrationConfig(startB, addrs...), dbPath(t))

	waitConfirmed(t, a.db, last)
	waitConfirmed(t, b.db, last)

	require.Greater(t, startB, startA)

	// The same UTXO set, block records and transactions at every height both cover...
	requireSameView(t, a.db, b.db, startB, last)

	// ... and on the same confirmed height the sets are identical.
	setA, setB := indexerUTXOs(t, a.db, last), indexerUTXOs(t, b.db, last)
	require.NotEmpty(t, setA)
	require.Equal(t, setA, setB)
	require.Equal(t, walletUTXOs(t, node, addrs...), setA)

	require.Equal(t, outboxTxids(t, a.db), outboxTxids(t, b.db))

	// The later indexer does not claim to know what was before its first block.
	_, err := b.db.GetUTXOs(startB - 1)
	require.ErrorIs(t, err, indexer.ErrHeightNotIndexed)

	requireNoFatal(t, a)
	requireNoFatal(t, b)
}

func TestIntegrationOutboxCarriesTheTransactionModel(t *testing.T) {
	t.Parallel()

	node := privateNode(t)
	node.Mine(t, regtest.CoinbaseMaturity+1)

	addr := node.NewAddress(t)
	cfg := integrationConfig(node.BlockCount(t)+1, addr)
	h := start(t, newClient(t, node), cfg, dbPath(t))

	txid := hashOf(t, node.Fund(t, addr, 123_456))
	node.Mine(t, confirmations)
	waitConfirmed(t, h.db, node.BlockCount(t)-confirmations+1)

	txs, err := h.db.GetUnprocessedConfirmedTxs(0)
	require.NoError(t, err)
	require.Len(t, txs, 1)

	tx := txs[0]
	require.Equal(t, txid, tx.TxID)
	require.False(t, tx.Coinbase)
	require.Positive(t, tx.Fee)
	require.Positive(t, tx.VSize)
	require.NotEmpty(t, tx.Inputs)
	require.NotNil(t, tx.Inputs[0].Prevout, "inputs carry the resolved prevout")
	require.Positive(t, tx.Inputs[0].Prevout.Value)

	var found bool

	for _, out := range tx.Outputs {
		if out.Address == addr {
			found = true

			require.EqualValues(t, 123_456, out.Value)
		}
	}

	require.True(t, found)

	// The block of the transaction is known by height and by hash, and agrees with the node.
	block, err := h.db.GetConfirmedBlockByHeight(tx.Height)
	require.NoError(t, err)
	require.Equal(t, tx.BlockHash, block.Hash)
	require.Contains(t, block.TxIDs, txid)

	height, err := h.db.GetBlockHeight(block.Hash)
	require.NoError(t, err)
	require.Equal(t, tx.Height, height)

	requireMatchesNode(t, node, h.db, tx.Height, tx.Height)

	require.NoError(t, h.db.MarkConfirmedTxsProcessed(txs))

	txs, err = h.db.GetUnprocessedConfirmedTxs(0)
	require.NoError(t, err)
	require.Empty(t, txs)
}

func TestIntegrationZMQTriggersTheSyncer(t *testing.T) {
	t.Parallel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	endpoint := "tcp://" + listener.Addr().String()
	require.NoError(t, listener.Close())

	node := privateNode(t, "-zmqpubhashblock="+endpoint)
	node.Mine(t, 3)

	trigger, err := indexer.NewZMQHashBlockTrigger(endpoint, hclog.NewNullLogger())
	require.NoError(t, err)

	t.Cleanup(func() { _ = trigger.Close() })

	db := openDB(t, dbPath(t))

	t.Cleanup(func() { _ = db.Close() })

	cfg := integrationConfig(0, node.NewAddress(t))
	cfg.ConfirmationBlockCount = 1

	idx, err := indexer.NewBlockIndexer(cfg, db, nil, nil)
	require.NoError(t, err)

	// Polling is an hour apart, so only the ZMQ notifications can make it follow the node.
	syncer := indexer.NewBlockSyncer(newClient(t, node), idx,
		indexer.BlockSyncerConfig{PollInterval: time.Hour}, trigger, nil)
	require.NoError(t, syncer.Sync())

	t.Cleanup(func() { _ = syncer.Close() })

	waitConfirmed(t, db, node.BlockCount(t))

	for range 3 {
		node.Mine(t, 1)
		waitConfirmed(t, db, node.BlockCount(t))
	}
}

// The block before the start height is replaced before anything is confirmed: the indexer
// re-anchors and follows the new branch instead of stopping.
func TestIntegrationReorgBelowTheStartHeightReAnchors(t *testing.T) {
	t.Parallel()

	node := privateNode(t)
	node.Mine(t, regtest.CoinbaseMaturity+1)

	base := node.BlockCount(t)
	startHeight := base + 3 // the anchor is base+2

	h := start(t, newClient(t, node), integrationConfig(startHeight, node.NewAddress(t)), dbPath(t))

	node.Mine(t, 3) // tip base+3 = startHeight: queued, not confirmed

	// The anchor (base+2) and the block above it are replaced by a longer branch.
	replaceFrom(t, node, base+2, 8)

	tip := node.BlockCount(t)
	waitConfirmed(t, h.db, tip-confirmations+1)
	requireNoFatal(t, h)

	requireMatchesNode(t, node, h.db, startHeight, tip-confirmations+1)

	first, err := h.db.GetConfirmedBlockByHeight(startHeight)
	require.NoError(t, err)

	var anchor string

	node.Call(t, "getblockhash", &anchor, startHeight-1)
	require.Equal(t, hashOf(t, anchor), first.PrevHash, "the first stored block continues the new anchor")
}
