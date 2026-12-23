package indexer_test

import (
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	indexerbbolt "github.com/Ethernal-Tech/bitcoin-infrastructure/indexer/db/bbolt"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/runes"
)

const runeSupply = 1_000_000

var (
	trackedRune = runes.RuneID{Block: 1, Tx: 1}
	foreignRune = runes.RuneID{Block: 77, Tx: 7}
)

func ptrTo[T any](v T) *T { return &v }

// runeHarness is an indexer with one confirmation that is driven block by block.
type runeHarness struct {
	t                *testing.T
	chain            *fakeChain
	db               *indexerbbolt.BBoltDatabase
	indexer          *indexer.BlockIndexer
	config           indexer.BlockIndexerConfig
	alerts           []error
	bridgingAddr     string
	bridging, fee    []byte
	other, burning   []byte
	confirmedPremine coin
}

func newRuneHarness(t *testing.T) *runeHarness {
	t.Helper()

	h := &runeHarness{t: t, chain: newFakeChain(t), burning: []byte{txscript.OP_RETURN}}

	bridgingAddr, bridging := testAddress(t, 1)
	feeAddr, fee := testAddress(t, 2)
	_, h.other = testAddress(t, 3)
	h.bridgingAddr, h.bridging, h.fee = bridgingAddr, bridging, fee

	h.config = testConfig(bridgingAddr, feeAddr)
	h.config.StartHeight = 1
	h.config.ConfirmationBlockCount = 1
	h.config.DeepReorgPolicy = indexer.DeepReorgRevert
	h.config.Rune = &indexer.RuneTrackerConfig{ID: trackedRune, BridgingAddresses: []string{bridgingAddr}}

	h.open(dbPath(t))

	return h
}

func (h *runeHarness) open(path string) {
	h.t.Helper()

	h.db = openDB(h.t, path)
	h.t.Cleanup(func() { _ = h.db.Close() })

	var err error

	h.indexer, err = indexer.NewBlockIndexer(h.config, h.db, nil, hclog.NewNullLogger())
	require.NoError(h.t, err)
	h.indexer.SetAlertFunc(func(err error) { h.alerts = append(h.alerts, err) })

	_, err = h.indexer.Reset()
	require.NoError(h.t, err)
}

// GetBlock implements indexer.BlockRetriever.
func (h *runeHarness) GetBlock(header indexer.BlockHeader) (*provider.Block, error) {
	return h.chain.GetBlockAtHeight(h.t.Context(), header.Hash, header.Height)
}

func (h *runeHarness) roll(height int64) error {
	block := h.chain.blocks[h.chain.best[height]]

	return h.indexer.RollForward(indexer.BlockHeader{
		Height: height, Hash: block.header.Hash, PrevHash: *block.header.PrevHash, Time: block.header.Time,
	}, h)
}

func (h *runeHarness) mine(txs ...provider.BlockTx) {
	h.t.Helper()

	h.chain.mine(h.t, txs...)
	require.NoError(h.t, h.roll(h.chain.tipHeight()))
}

// revert drops the newest blocks from the chain and from the indexer.
func (h *runeHarness) revert(blocks int) {
	h.t.Helper()

	h.chain.best = h.chain.best[:len(h.chain.best)-blocks]
	tip := h.chain.tipHeight()
	require.NoError(h.t, h.indexer.RollBackward(indexer.BlockPoint{Height: tip, Hash: h.chain.best[tip]}))
}

func stoneOut(t *testing.T, stone runes.Runestone) *wire.TxOut {
	t.Helper()

	script, err := stone.Script()
	require.NoError(t, err)

	return wire.NewTxOut(0, script)
}

// etch confirms the premine at the bridging address, in the transaction of trackedRune.
func (h *runeHarness) etch() {
	h.t.Helper()

	tx, coins := payTx(h.t, []coin{freshCoin(10_000)}, wire.NewTxOut(9_000, h.bridging),
		stoneOut(h.t, runes.Runestone{Etching: &runes.Etching{Premine: ptrTo(runes.NewUint128(runeSupply))}}))
	h.mine(tx)
	h.confirmedPremine = coins[0]
}

func (h *runeHarness) requireSupply(height int64, burned, bridging uint64) {
	h.t.Helper()

	supply, err := indexer.GetRuneSupply(h.db, []string{h.bridgingAddr}, height)
	require.NoError(h.t, err)
	require.Equal(h.t, &indexer.RuneSupply{
		Supply: runes.NewUint128(runeSupply), Burned: runes.NewUint128(burned), Bridging: runes.NewUint128(bridging),
		Circulating: runes.NewUint128(runeSupply - burned - bridging),
	}, supply)
}

func (h *runeHarness) txRunes(txid indexer.Hash) *indexer.TxRunes {
	h.t.Helper()

	tx, err := h.db.GetTx(txid)
	require.NoError(h.t, err)

	return tx.Runes
}

func received(vout uint32, amount uint64) indexer.RuneOutput {
	return indexer.RuneOutput{Vout: vout, Amount: runes.NewUint128(amount)}
}

func edictOf(id runes.RuneID, amount uint64, output uint32) runes.Edict {
	return runes.Edict{ID: id, Amount: runes.NewUint128(amount), Output: output}
}

// AD-1266: etching, payout, returns, an edict that claims more than there is, a payment without a
// runestone, a cenotaph and a burn, with the exact balances after each.
func TestRuneTracker_History(t *testing.T) {
	t.Parallel()

	h := newRuneHarness(t)
	h.etch() // 1
	h.requireSupply(1, 0, runeSupply)

	// payout of 300 to a user, the change is at the bridging address
	payout, payoutCoins := payTx(t, []coin{h.confirmedPremine},
		wire.NewTxOut(1_000, h.other), wire.NewTxOut(1_000, h.bridging), wire.NewTxOut(3_000, h.bridging),
		stoneOut(t, runes.Runestone{Edicts: []runes.Edict{edictOf(trackedRune, 300, 0)}, Pointer: ptrTo(uint32(1))}))
	h.mine(payout) // 2
	h.requireSupply(2, 0, runeSupply-300)

	utxos, err := h.db.GetUTXOsByAddress(h.bridgingAddr, 2)
	require.NoError(t, err)
	require.Len(t, utxos, 2)

	for _, utxo := range utxos {
		if utxo.Vout == 1 {
			require.Equal(t, runes.NewUint128(runeSupply-300), utxo.Runes)
		} else {
			require.True(t, utxo.Runes.IsZero(), "a plain coin")
		}
	}

	// the user returns 100, and in the same block spends the change without a runestone
	back, backCoins := payTx(t, payoutCoins[:1], wire.NewTxOut(400, h.bridging), wire.NewTxOut(400, h.other),
		stoneOut(t, runes.Runestone{Edicts: []runes.Edict{edictOf(trackedRune, 100, 0)}, Pointer: ptrTo(uint32(1))}))
	plain, plainCoins := payTx(t, backCoins[1:2], wire.NewTxOut(300, h.other))
	h.mine(back, plain) // 3
	h.requireSupply(3, 0, runeSupply-200)
	require.Equal(t, &indexer.TxRunes{Outputs: []indexer.RuneOutput{received(0, 100), received(1, 200)}}, h.txRunes(back.Txid))

	// somebody without the rune claims to deposit it, together with runes that are not tracked
	claim, _ := payTx(t, []coin{freshCoin(1_000)}, wire.NewTxOut(500, h.bridging),
		stoneOut(t, runes.Runestone{Edicts: []runes.Edict{edictOf(trackedRune, 1_000_000, 0), edictOf(foreignRune, 5, 0)}}))
	h.mine(claim) // 4
	h.requireSupply(4, 0, runeSupply-200)
	require.Equal(t, &indexer.TxRunes{ForeignRunes: []runes.RuneID{foreignRune}}, h.txRunes(claim.Txid))

	// an edict above the balance is credited with the balance
	over, _ := payTx(t, plainCoins, wire.NewTxOut(200, h.bridging),
		stoneOut(t, runes.Runestone{Edicts: []runes.Edict{edictOf(trackedRune, 1_000_000, 0)}}))
	h.mine(over) // 5
	h.requireSupply(5, 0, runeSupply)
	require.Equal(t, []indexer.RuneOutput{received(0, 200)}, h.txRunes(over.Txid).Outputs)

	// a cenotaph (unknown even tag 126) burns what the bridging address got back from the user
	cenotaph, _ := payTx(t, backCoins[:1], wire.NewTxOut(300, h.bridging),
		wire.NewTxOut(0, []byte{txscript.OP_RETURN, txscript.OP_13, txscript.OP_DATA_2, 126, 0}))
	h.mine(cenotaph) // 6
	h.requireSupply(6, 100, runeSupply-100)
	require.Equal(t, &indexer.TxRunes{Burned: runes.NewUint128(100)}, h.txRunes(cenotaph.Txid))

	// runes at the fee address raise an alert
	require.Empty(t, h.alerts)

	toFee, _ := payTx(t, payoutCoins[1:2], wire.NewTxOut(500, h.fee), wire.NewTxOut(500, h.bridging),
		stoneOut(t, runes.Runestone{Edicts: []runes.Edict{edictOf(trackedRune, 7, 0)}, Pointer: ptrTo(uint32(1))}))
	h.mine(toFee) // 7
	h.requireSupply(7, 100, runeSupply-107)
	require.Len(t, h.alerts, 1)
	require.ErrorIs(t, h.alerts[0], indexer.ErrMisplacedRunes)

	// earlier heights still give their own answer, and before the etching there is none
	h.requireSupply(2, 0, runeSupply-300)
	h.requireSupply(5, 0, runeSupply)

	_, err = h.db.GetRuneState(8)
	require.ErrorIs(t, err, indexer.ErrHeightNotConfirmed)

	// the same after the last blocks are replaced
	h.revert(3)
	h.requireSupply(4, 0, runeSupply-200)
	h.mine(over)
	h.requireSupply(5, 0, runeSupply)
}

// replay is what the tracker has to know, worked out with the balances of every rune.
type replay struct {
	balances map[wire.OutPoint]runes.Balances
	burned   runes.Balances
}

func (h *runeHarness) replay(upTo int64) *replay {
	h.t.Helper()

	r := &replay{balances: map[wire.OutPoint]runes.Balances{}, burned: runes.Balances{}}

	for height := int64(1); height <= upTo; height++ {
		for i, tx := range h.chain.blocks[h.chain.best[height]].txs {
			id := runes.RuneID{Block: uint64(height), Tx: uint32(i)}

			result, err := runes.Simulate(tx.Tx, r.balances, runes.ChainEffects{Etched: &id})
			require.NoError(h.t, err)

			for _, in := range tx.Tx.TxIn {
				delete(r.balances, in.PreviousOutPoint)
			}

			for vout, balances := range result.Outputs {
				if balances != nil {
					r.balances[*wire.NewOutPoint(&tx.Txid, uint32(vout))] = balances
				}
			}

			for id, amount := range result.Burned {
				r.burned[id], _ = r.burned[id].Add(amount)
			}
		}
	}

	return r
}

func (h *runeHarness) requireMatchesReplay() {
	h.t.Helper()

	tip := h.chain.tipHeight()
	expected := h.replay(tip)

	want, got := map[wire.OutPoint]runes.Uint128{}, map[wire.OutPoint]runes.Uint128{}

	for op, balances := range expected.balances {
		if amount := balances[trackedRune]; !amount.IsZero() {
			want[op] = amount
		}
	}

	outpoints, err := h.db.GetRuneOutpoints()
	require.NoError(h.t, err)

	for _, o := range outpoints {
		got[*wire.NewOutPoint(&o.TxID, o.Vout)] = o.Amount
	}

	require.Equal(h.t, want, got)

	// the same on the coins of the addresses of interest, at an earlier height too
	for _, height := range []int64{tip, 1 + rand.Int64N(tip)} {
		expected := h.replay(height)

		utxos, err := h.db.GetUTXOs(height)
		require.NoError(h.t, err)

		for _, utxo := range utxos {
			require.Equal(h.t, expected.balances[*wire.NewOutPoint(&utxo.TxID, utxo.Vout)][trackedRune], utxo.Runes)
		}

		state, err := h.db.GetRuneState(height)
		require.NoError(h.t, err)
		require.Equal(h.t, expected.burned[trackedRune], state.Burned)

		_, err = indexer.GetRuneSupply(h.db, []string{h.bridgingAddr}, height)
		require.NoError(h.t, err)
	}
}

// AD-1266: random transactions, also with runes that are not tracked, with blocks that get replaced
// and restarts: the tracker always has what a replay of the whole chain gives.
func TestRuneTracker_RandomHistoryWithReorgs(t *testing.T) {
	t.Parallel()

	for range 8 {
		h := newRuneHarness(t)
		h.etch()

		for range 40 {
			switch rand.IntN(6) {
			case 0:
				if blocks := 1 + rand.IntN(4); h.chain.tipHeight()-int64(blocks) >= 1 {
					h.revert(blocks)
				}
			case 1:
				_, err := h.indexer.Reset()
				require.NoError(t, err)
			default:
				h.mine(h.randomTxs(1 + rand.IntN(6))...)
			}

			h.requireMatchesReplay()
		}
	}
}

// randomTxs returns transactions that spend outputs with runes, some of them each other's.
func (h *runeHarness) randomTxs(count int) []provider.BlockTx {
	h.t.Helper()

	// what is unspent, whether it has runes or not does not matter
	unspent := map[wire.OutPoint]*wire.TxOut{}

	for _, hash := range h.chain.best[1:] {
		for _, tx := range h.chain.blocks[hash].txs {
			for _, in := range tx.Tx.TxIn {
				delete(unspent, in.PreviousOutPoint)
			}

			for vout, out := range tx.Tx.TxOut {
				if out.PkScript[0] != txscript.OP_RETURN && !tx.Coinbase {
					unspent[*wire.NewOutPoint(&tx.Txid, uint32(vout))] = out
				}
			}
		}
	}

	var (
		result  = make([]provider.BlockTx, 0, count)
		scripts = [][]byte{h.bridging, h.fee, h.other, h.other, h.burning}
	)

	for range count {
		inputs := []coin{freshCoin(1_000_000)}

		for op, out := range unspent {
			if len(inputs) > 2 {
				break
			}

			inputs = append(inputs, coin{outpoint: op, out: out})

			delete(unspent, op)
		}

		outs := make([]*wire.TxOut, 1+rand.IntN(4), 5)
		for i := range outs {
			outs[i] = wire.NewTxOut(1_000, scripts[rand.IntN(len(scripts))])
		}

		if rand.IntN(5) != 0 {
			outs = slices.Insert(outs, rand.IntN(len(outs)+1), h.randomStone(len(outs)+1))
		}

		tx, created := payTx(h.t, inputs, outs...)
		result = append(result, tx)

		for _, c := range created {
			if c.out.PkScript[0] != txscript.OP_RETURN {
				unspent[c.outpoint] = c.out
			}
		}
	}

	return result
}

func (h *runeHarness) randomStone(outputs int) *wire.TxOut {
	var stone runes.Runestone

	for range rand.IntN(4) {
		id := trackedRune
		if rand.IntN(4) == 0 {
			id = runes.RuneID{Block: uint64(1 + rand.IntN(10)), Tx: uint32(rand.IntN(4))}
		}

		stone.Edicts = append(stone.Edicts, edictOf(id, uint64(rand.IntN(3))*uint64(rand.IntN(runeSupply)), uint32(rand.IntN(outputs+1))))
	}

	if rand.IntN(2) == 0 {
		stone.Pointer = ptrTo(uint32(rand.IntN(outputs)))
	}

	if rand.IntN(6) == 0 {
		stone.Etching = &runes.Etching{Premine: ptrTo(runes.NewUint128(1 + rand.Uint64N(1000)))}
	}

	out := stoneOut(h.t, stone)
	if rand.IntN(10) == 0 {
		out.PkScript = []byte{txscript.OP_RETURN, txscript.OP_13, txscript.OP_1} // a cenotaph
	}

	return out
}

func TestRuneTracker_InvalidEtching(t *testing.T) {
	t.Parallel()

	premine := ptrTo(runes.NewUint128(5))

	for name, stone := range map[string]*runes.Runestone{
		"no transaction there": nil,
		"no etching":           {},
		"no premine":           {Etching: &runes.Etching{}},
		"premine of 0":         {Etching: &runes.Etching{Premine: &runes.Uint128{}}},
		"open to mints":        {Etching: &runes.Etching{Premine: premine, Terms: &runes.Terms{Cap: ptrTo(runes.NewUint128(1))}}},
		"cenotaph":             {Etching: &runes.Etching{Premine: premine}, Pointer: ptrTo(uint32(9))},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newRuneHarness(t)

			var txs []provider.BlockTx

			if stone != nil {
				tx, _ := payTx(t, []coin{freshCoin(1_000)}, wire.NewTxOut(500, h.bridging), stoneOut(t, *stone))
				txs = append(txs, tx)
			}

			h.chain.mine(t, txs...)

			err := h.roll(1)
			require.ErrorIs(t, err, indexer.ErrInvalidEtching)
			require.ErrorIs(t, err, indexer.ErrBlockIndexerFatal)

			point, err := h.db.GetLatestConfirmedPoint()
			require.NoError(t, err)
			require.Nil(t, point, "the block is not stored")
		})
	}
}

// AD-1266: terms without a cap, or with a cap of 0, allow no mint, so the supply is fixed.
func TestRuneTracker_TermsWithoutMints(t *testing.T) {
	t.Parallel()

	for name, terms := range map[string]*runes.Terms{
		"no cap":   {Amount: ptrTo(runes.NewUint128(5))},
		"cap of 0": {Amount: ptrTo(runes.NewUint128(5)), Cap: &runes.Uint128{}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newRuneHarness(t)
			tx, _ := payTx(t, []coin{freshCoin(1_000)}, wire.NewTxOut(500, h.bridging), stoneOut(t, runes.Runestone{
				Etching: &runes.Etching{Premine: ptrTo(runes.NewUint128(runeSupply)), Terms: terms},
			}))
			h.mine(tx)
			h.requireSupply(1, 0, runeSupply)
		})
	}
}

// AD-1266: 0:0 in an edict is the rune that the transaction etches: the tracked one is not foreign,
// another one is reported with its real id, and without an etching the edict does nothing.
func TestRuneTracker_EdictOfTheEtchedRune(t *testing.T) {
	t.Parallel()

	h := newRuneHarness(t)
	stone := runes.Runestone{
		Etching: &runes.Etching{Premine: ptrTo(runes.NewUint128(runeSupply))},
		Edicts:  []runes.Edict{edictOf(runes.RuneID{}, runeSupply, 0)},
	}

	tracked, _ := payTx(t, []coin{freshCoin(1_000)}, wire.NewTxOut(500, h.bridging), stoneOut(t, stone))
	h.mine(tracked)
	h.requireSupply(1, 0, runeSupply)
	require.Equal(t, &indexer.TxRunes{Outputs: []indexer.RuneOutput{received(0, runeSupply)}}, h.txRunes(tracked.Txid))

	other, _ := payTx(t, []coin{freshCoin(1_000)}, wire.NewTxOut(500, h.bridging), stoneOut(t, stone))
	stone.Etching = nil
	nothing, _ := payTx(t, []coin{freshCoin(1_000)}, wire.NewTxOut(500, h.bridging), stoneOut(t, stone))
	h.mine(other, nothing)
	h.requireSupply(2, 0, runeSupply)
	require.Equal(t, &indexer.TxRunes{ForeignRunes: []runes.RuneID{{Block: 2, Tx: 1}}}, h.txRunes(other.Txid))
	require.Nil(t, h.txRunes(nothing.Txid))
}

// AD-1266: a replacement of the etching may be one that ord rejects, so the indexer stops and keeps
// what it has instead of following it.
func TestRuneTracker_ReplacedEtchingIsFatal(t *testing.T) {
	t.Parallel()

	for _, policy := range []indexer.DeepReorgPolicy{indexer.DeepReorgFatal, indexer.DeepReorgRevert} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()

			h := newRuneHarness(t)
			h.config.DeepReorgPolicy = policy
			h.open(dbPath(t))
			h.etch()
			h.mine()

			latest := int64(2)

			// down to the block of the etching is an ordinary deep reorg
			if policy == indexer.DeepReorgRevert {
				h.revert(1)

				latest = 1
			}

			err := h.indexer.RollBackward(indexer.BlockPoint{Height: 0, Hash: h.chain.best[0]})
			require.ErrorIs(t, err, indexer.ErrEtchingReplaced)
			require.ErrorIs(t, err, indexer.ErrDeepReorg)
			require.ErrorIs(t, err, indexer.ErrBlockIndexerFatal)
			h.requireSupply(latest, 0, runeSupply)
		})
	}
}

func TestRuneTracker_Config(t *testing.T) {
	t.Parallel()

	h := newRuneHarness(t)
	other, _ := testAddress(t, 9)

	for name, change := range map[string]func(*indexer.BlockIndexerConfig){
		"start above the etching": func(c *indexer.BlockIndexerConfig) { c.StartHeight = 2 },
		"no id":                   func(c *indexer.BlockIndexerConfig) { c.Rune = &indexer.RuneTrackerConfig{} },
		"no bridging address":     func(c *indexer.BlockIndexerConfig) { c.Rune = &indexer.RuneTrackerConfig{ID: trackedRune} },
		"invalid bridging address": func(c *indexer.BlockIndexerConfig) {
			c.Rune = &indexer.RuneTrackerConfig{ID: trackedRune, BridgingAddresses: []string{"x"}}
		},
		"address without interest": func(c *indexer.BlockIndexerConfig) {
			c.Rune = &indexer.RuneTrackerConfig{ID: trackedRune, BridgingAddresses: []string{other}}
		},
	} {
		config := h.config
		change(&config)

		db := openDB(t, dbPath(t))
		_, err := indexer.NewBlockIndexer(config, db, nil, hclog.NewNullLogger())
		require.ErrorIs(t, err, indexer.ErrInvalidConfig, name)
		require.NoError(t, db.Close())
	}

	// the balances of an existing database do not fit another rune, or none
	for _, change := range []func(*indexer.BlockIndexerConfig){
		func(c *indexer.BlockIndexerConfig) { c.Rune = nil },
		func(c *indexer.BlockIndexerConfig) {
			c.Rune = &indexer.RuneTrackerConfig{ID: foreignRune, BridgingAddresses: c.Rune.BridgingAddresses}
		},
	} {
		config := h.config
		change(&config)

		_, err := indexer.NewBlockIndexer(config, h.db, nil, hclog.NewNullLogger())
		require.ErrorIs(t, err, indexer.ErrStoreMismatch)
	}

	// before the etching there is no state
	config := h.config
	config.StartHeight = 0
	h.config = config
	h.open(dbPath(t))

	genesis := h.chain.blocks[h.chain.best[0]]
	require.NoError(t, h.indexer.RollForward(indexer.BlockHeader{Height: 0, Hash: genesis.header.Hash}, h))

	_, err := h.db.GetRuneState(0)
	require.ErrorIs(t, err, indexer.ErrNotFound)
}
