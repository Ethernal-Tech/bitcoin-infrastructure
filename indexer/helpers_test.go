package indexer_test

import (
	"context"
	"encoding/binary"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	indexerbbolt "github.com/Ethernal-Tech/bitcoin-infrastructure/indexer/db/bbolt"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
)

// testPollInterval is how often the syncers of the tests poll their node.
var testPollInterval = 5 * time.Millisecond

// testAddress returns a regtest P2WPKH address and its script, distinct for each n.
func testAddress(t *testing.T, n byte) (string, []byte) {
	t.Helper()

	hash := make([]byte, 20)
	hash[0], hash[19] = n, 0xAA

	addr, err := address.NewAddressWitnessPubKeyHash(hash, &chaincfg.RegressionNetParams)
	require.NoError(t, err)

	script, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)

	return addr.EncodeAddress(), script
}

// coin is an output a test transaction spends.
type coin struct {
	outpoint wire.OutPoint
	out      *wire.TxOut
}

// fakeBlock is a block of the fake chain.
type fakeBlock struct {
	header provider.BlockHeader
	txs    []provider.BlockTx
}

// fakeChain is an in-memory node: blocks without proof of work, reorgs by truncating the best
// chain and mining again. It implements indexer.ChainSource.
type fakeChain struct {
	mu     sync.Mutex
	blocks map[chainhash.Hash]*fakeBlock
	best   []chainhash.Hash
	nonce  uint64

	// missingPrevouts makes GetBlock fail like a pruned node without undo data.
	missingPrevouts bool
	// hidden makes the node unaware of every block above the given height (a lagging provider).
	hiddenAbove int64
	getBlockCnt int
	bestCnt     int
	// flaky makes every second GetBestBlockHash fail, a transient node error.
	flaky bool
}

var _ indexer.ChainSource = (*fakeChain)(nil)

func newFakeChain(t *testing.T) *fakeChain {
	t.Helper()

	c := &fakeChain{blocks: map[chainhash.Hash]*fakeBlock{}, hiddenAbove: -1}
	c.mine(t)

	return c
}

func (c *fakeChain) tipHeight() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()

	return int64(len(c.best)) - 1
}

// mine adds a block on the best chain with a coinbase paying nowhere in particular and txs.
func (c *fakeChain) mine(t *testing.T, txs ...provider.BlockTx) chainhash.Hash {
	t.Helper()

	c.mu.Lock()
	defer c.mu.Unlock()

	return c.mineLocked(txs)
}

func (c *fakeChain) mineLocked(txs []provider.BlockTx) chainhash.Hash {
	c.nonce++

	height := int64(len(c.best))

	var prev chainhash.Hash

	var prevPtr *chainhash.Hash

	if height > 0 {
		prev = c.best[height-1]
		prevPtr = &prev
	}

	coinbase := wire.NewMsgTx(2)
	coinbase.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&chainhash.Hash{}, wire.MaxPrevOutIndex),
		binary.BigEndian.AppendUint64(nil, c.nonce), nil))
	coinbase.AddTxOut(wire.NewTxOut(5_000_000_000, []byte{txscript.OP_TRUE}))

	all := append([]provider.BlockTx{{Tx: coinbase, Txid: coinbase.TxHash(), Coinbase: true}}, txs...)

	hash := chainhash.DoubleHashH(binary.BigEndian.AppendUint64(prev[:], c.nonce))
	c.blocks[hash] = &fakeBlock{
		header: provider.BlockHeader{
			Hash: hash, Height: height, PrevHash: prevPtr, Time: 1_700_000_000 + height*600, TxCount: int64(len(all)),
		},
		txs: all,
	}
	c.best = append(c.best, hash)

	return hash
}

// reorg replaces the newest depth blocks by depth+1 new ones (the new chain is longer). txs of
// the new blocks are given per block, in order; missing ones are empty blocks.
func (c *fakeChain) reorg(t *testing.T, depth int, newBlockTxs ...[]provider.BlockTx) {
	t.Helper()

	c.mu.Lock()
	defer c.mu.Unlock()

	require.Less(t, depth, len(c.best))

	c.best = c.best[:len(c.best)-depth]

	for i := 0; i <= depth; i++ {
		var txs []provider.BlockTx
		if i < len(newBlockTxs) {
			txs = newBlockTxs[i]
		}

		c.mineLocked(txs)
	}
}

// ChainSource.

func (c *fakeChain) visibleTip() int64 {
	if c.hiddenAbove >= 0 {
		return min(c.hiddenAbove, int64(len(c.best))-1)
	}

	return int64(len(c.best)) - 1
}

func (c *fakeChain) setMissingPrevouts(missing bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.missingPrevouts = missing
}

func (c *fakeChain) setFlaky(flaky bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.flaky = flaky
}

func (c *fakeChain) blockFetches() int {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.getBlockCnt
}

func (c *fakeChain) hide(height int64) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.hiddenAbove = height
}

func (c *fakeChain) bestHashCalls() int {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.bestCnt
}

func (c *fakeChain) GetBestBlockHash(context.Context) (chainhash.Hash, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.bestCnt++

	if c.flaky && c.bestCnt%2 == 0 {
		return chainhash.Hash{}, errors.New("transient node error")
	}

	return c.best[c.visibleTip()], nil
}

func (c *fakeChain) GetBlockHash(_ context.Context, height int64) (chainhash.Hash, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if height < 0 || height > c.visibleTip() {
		return chainhash.Hash{}, provider.ErrNotFound
	}

	return c.best[height], nil
}

func (c *fakeChain) GetBlockHeader(_ context.Context, hash chainhash.Hash) (provider.BlockHeader, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	block, ok := c.blocks[hash]
	if !ok || (c.hiddenAbove >= 0 && block.header.Height > c.hiddenAbove) {
		return provider.BlockHeader{}, provider.ErrNotFound
	}

	return block.header, nil
}

func (c *fakeChain) GetBlockAtHeight(_ context.Context, hash chainhash.Hash, _ int64) (*provider.Block, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.getBlockCnt++

	block, ok := c.blocks[hash]
	if !ok {
		return nil, provider.ErrNotFound
	}

	if int64(len(c.best)) <= block.header.Height || c.best[block.header.Height] != hash {
		return nil, provider.ErrNotOnBestChain
	}

	if c.missingPrevouts {
		return nil, provider.ErrPrevoutsUnavailable
	}

	return &provider.Block{BlockHeader: block.header, Txs: block.txs}, nil
}

// Transactions.

// payTx builds a transaction that spends the coins and pays the outputs; the fee is what is
// left. The first return value is the transaction of the block, the others the coins it creates.
func payTx(t *testing.T, inputs []coin, outs ...*wire.TxOut) (provider.BlockTx, []coin) {
	t.Helper()

	msg := wire.NewMsgTx(2)
	btx := provider.BlockTx{Tx: msg}

	var in, out int64

	for _, c := range inputs {
		msg.AddTxIn(wire.NewTxIn(&c.outpoint, nil, [][]byte{{1, 2, 3}}))

		btx.Prevouts = append(btx.Prevouts, c.out)
		in += c.out.Value
	}

	for _, o := range outs {
		msg.AddTxOut(o)

		out += o.Value
	}

	require.GreaterOrEqual(t, in, out)

	btx.Txid = msg.TxHash()
	btx.Fee = in - out

	created := make([]coin, len(outs))
	for i, o := range outs {
		created[i] = coin{outpoint: *wire.NewOutPoint(&btx.Txid, uint32(i)), out: o}
	}

	return btx, created
}

var fakeCoinCounter atomic.Uint64

// freshCoin is an output of some earlier transaction, for transactions that need an input.
func freshCoin(value int64) coin {
	hash := chainhash.DoubleHashH(binary.BigEndian.AppendUint64([]byte("coin"), fakeCoinCounter.Add(1)))

	return coin{
		outpoint: *wire.NewOutPoint(&hash, 0),
		out:      wire.NewTxOut(value, []byte{txscript.OP_TRUE, txscript.OP_TRUE}),
	}
}

// deposit is a transaction paying value to script from a fresh coin; it returns the coin created.
func deposit(t *testing.T, script []byte, value int64) (provider.BlockTx, coin) {
	t.Helper()

	btx, created := payTx(t, []coin{freshCoin(value + 1000)}, wire.NewTxOut(value, script))

	return btx, created[0]
}

// Indexer harness.

type harness struct {
	chain   *fakeChain
	db      *indexerbbolt.BBoltDatabase
	indexer *indexer.BlockIndexer
	syncer  *indexer.BlockSyncer
}

func testConfig(addrs ...string) indexer.BlockIndexerConfig {
	return indexer.BlockIndexerConfig{
		Network:                common.NetworkRegtest,
		ConfirmationBlockCount: 3,
		AddressesOfInterest:    addrs,
	}
}

func openDB(t *testing.T, path string) *indexerbbolt.BBoltDatabase {
	t.Helper()

	db, err := indexerbbolt.NewDatabase(path)
	require.NoError(t, err)

	return db
}

// start opens the database at path, creates the indexer and starts a syncer on chain. The
// syncer and the database are closed when the test ends (and may be closed earlier with stop).
func start(t *testing.T, chain indexer.ChainSource, cfg indexer.BlockIndexerConfig, path string) *harness {
	t.Helper()

	return startWith(t, chain, cfg, path, nil, nil)
}

func startWith(
	t *testing.T, chain indexer.ChainSource, cfg indexer.BlockIndexerConfig, path string,
	wrap func(indexer.BlockSyncerHandler) indexer.BlockSyncerHandler, trigger indexer.HeadTrigger,
) *harness {
	t.Helper()

	return startCustom(t, chain, cfg, indexer.BlockSyncerConfig{PollInterval: testPollInterval}, path, wrap, trigger)
}

func startCustom(
	t *testing.T, chain indexer.ChainSource, cfg indexer.BlockIndexerConfig, syncerCfg indexer.BlockSyncerConfig,
	path string, wrap func(indexer.BlockSyncerHandler) indexer.BlockSyncerHandler, trigger indexer.HeadTrigger,
) *harness {
	t.Helper()

	db := openDB(t, path)

	idx, err := indexer.NewBlockIndexer(cfg, db, nil, hclog.NewNullLogger())
	require.NoError(t, err)

	var handler indexer.BlockSyncerHandler = idx
	if wrap != nil {
		handler = wrap(idx)
	}

	syncer := indexer.NewBlockSyncer(chain, handler, syncerCfg, trigger, hclog.NewNullLogger())
	require.NoError(t, syncer.Sync())

	h := &harness{db: db, indexer: idx, syncer: syncer}
	if fc, ok := chain.(*fakeChain); ok {
		h.chain = fc
	}

	t.Cleanup(h.stop)

	return h
}

func (h *harness) stop() {
	_ = h.syncer.Close()
	_ = h.db.Close() // closing twice returns nil in bbolt
}

func dbPath(t *testing.T) string {
	t.Helper()

	return filepath.Join(t.TempDir(), "indexer.db")
}

// waitConfirmed waits until the latest confirmed block is at height.
func waitConfirmed(t *testing.T, db indexer.StorageHandler, height int64) {
	t.Helper()

	require.Eventually(t, func() bool {
		point, err := db.GetLatestConfirmedPoint()

		return err == nil && point != nil && point.Height == height
	}, 30*time.Second, 5*time.Millisecond, "latest confirmed block never reached height %d", height)
}

// requireNoFatal fails on a fatal error; the non-fatal alert on the channel is ignored.
func requireNoFatal(t *testing.T, h *harness) {
	t.Helper()

	select {
	case err := <-h.syncer.ErrorCh():
		if errors.Is(err, indexer.ErrBlockIndexerFatal) {
			require.FailNow(t, "unexpected fatal error", "%v", err)
		}
	default:
	}
}
