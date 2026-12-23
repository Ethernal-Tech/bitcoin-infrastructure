//go:build integration

package runes

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"math/rand/v2"
	"os"
	"os/exec"
	"slices"
	"testing"
	"time"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/testutil/regtest"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

const (
	ordCases       = 10_000 // transactions that move or burn runes
	ordTxsPerBlock = 100
	ordTimeout     = 5 * time.Minute
)

// minedRune is a rune of the chain with what decides whether it can be minted.
type minedRune struct {
	id    RuneID
	terms *Terms
	mints Uint128
}

// mint returns what a mint in the block gives, and counts it.
func (r *minedRune) mint(height uint64) Uint128 {
	if r.terms == nil || r.mints.Cmp(orZero(r.terms.Cap)) >= 0 {
		return Uint128{}
	}

	starts := func(at *uint64, base uint64) bool { return at == nil || height >= base+*at }
	ends := func(at *uint64, base uint64) bool { return at != nil && height >= base+*at }

	if !starts(r.terms.HeightStart, 0) || !starts(r.terms.OffsetStart, r.id.Block) ||
		ends(r.terms.HeightEnd, 0) || ends(r.terms.OffsetEnd, r.id.Block) {
		return Uint128{}
	}

	r.mints, _ = r.mints.Add(u(1))

	return orZero(r.terms.Amount)
}

// runeChain makes random transactions and keeps what Simulate says about them.
type runeChain struct {
	rand      *rand.Rand
	runes     []*minedRune
	balances  map[wire.OutPoint]Balances
	burned    Balances
	coins     []wire.OutPoint // outputs that the next transactions can spend
	cenotaphs int
	moving    int // transactions that had runes to give away
}

func (c *runeChain) amount() Uint128 {
	switch c.rand.IntN(4) {
	case 0:
		return Uint128{}
	case 1:
		return u(c.rand.Uint64N(20))
	default:
		return Uint128{Hi: c.rand.Uint64() >> (30 + c.rand.IntN(35)), Lo: c.rand.Uint64() >> c.rand.IntN(65)}
	}
}

// runestone returns a random runestone, often about the runes of the inputs.
func (c *runeChain) runestone(inputs []wire.OutPoint, outputs int) Runestone {
	var (
		stone Runestone
		ids   = []RuneID{{}, {1, 1}}
	)

	for _, op := range inputs {
		for id := range c.balances[op] {
			ids = append(ids, id)
		}
	}

	// map order is random and not from the seed
	slices.SortFunc(ids, RuneID.Compare)

	for range c.rand.IntN(6) {
		stone.Edicts = append(stone.Edicts, Edict{
			ID: ids[c.rand.IntN(len(ids))], Amount: c.amount(), Output: uint32(c.rand.IntN(outputs + 1)),
		})
	}

	if c.rand.IntN(3) == 0 {
		stone.Pointer = ptr(uint32(c.rand.IntN(outputs)))
	}

	if c.rand.IntN(6) == 0 && len(c.runes) > 0 {
		stone.Mint = &c.runes[c.rand.IntN(len(c.runes))].id
	}

	if c.rand.IntN(12) == 0 || len(c.runes) < 5 {
		// without a name: that needs no commitment
		stone.Etching = &Etching{Premine: ptr(c.amount())}

		if c.rand.IntN(2) == 0 {
			stone.Etching.Terms = &Terms{Amount: ptr(u(c.rand.Uint64())), Cap: ptr(u(c.rand.Uint64N(20)))}

			if c.rand.IntN(3) == 0 {
				stone.Etching.Terms.OffsetStart = ptr(c.rand.Uint64N(10))
				stone.Etching.Terms.OffsetEnd = ptr(c.rand.Uint64N(40))
			}
		}
	}

	return stone
}

func (c *runeChain) next(t *testing.T) *wire.MsgTx {
	t.Helper()

	tx := wire.NewMsgTx(2)

	for range min(1+c.rand.IntN(3), len(c.coins)) {
		i := c.rand.IntN(len(c.coins))
		// OP_1 spends an empty script too
		tx.AddTxIn(wire.NewTxIn(&c.coins[i], []byte{txscript.OP_1}, nil))
		c.coins[i] = c.coins[len(c.coins)-1]
		c.coins = c.coins[:len(c.coins)-1]
	}

	for range 1 + c.rand.IntN(5) {
		tx.AddTxOut(wire.NewTxOut(0, [][]byte{spendable, spendable, spendable, nil, burning}[c.rand.IntN(5)]))
	}

	if c.rand.IntN(6) == 0 {
		return tx
	}

	inputs := make([]wire.OutPoint, len(tx.TxIn))
	for i, in := range tx.TxIn {
		inputs[i] = in.PreviousOutPoint
	}

	script := mustScript(t, c.runestone(inputs, len(tx.TxOut)+1))
	if c.rand.IntN(8) == 0 {
		script[c.rand.IntN(len(script))] ^= 1 << c.rand.IntN(8) // often a cenotaph
	}

	tx.AddTxOut(wire.NewTxOut(0, script))
	last, other := len(tx.TxOut)-1, c.rand.IntN(len(tx.TxOut))
	tx.TxOut[last], tx.TxOut[other] = tx.TxOut[other], tx.TxOut[last]

	return tx
}

// apply records what Simulate says about the transaction at the given place of the chain.
func (c *runeChain) apply(t *testing.T, tx *wire.MsgTx, id RuneID) {
	t.Helper()

	var (
		effects ChainEffects
		etching *Etching
		mint    *RuneID
	)

	stone, cenotaph := Decipher(tx)

	switch {
	case cenotaph != nil:
		c.cenotaphs++

		mint = cenotaph.Mint
	case stone != nil:
		mint = stone.Mint

		// a name would need a commitment, which no transaction here has
		if stone.Etching != nil && stone.Etching.Rune == nil {
			etching, effects.Etched = stone.Etching, &id
		}
	}

	if mint != nil {
		for _, r := range c.runes {
			if r.id == *mint {
				effects.Minted = r.mint(id.Block)
			}
		}
	}

	result, err := Simulate(tx, c.balances, effects)
	require.NoError(t, err)

	if len(result.Burned) > 0 || slices.ContainsFunc(result.Outputs, func(b Balances) bool { return b != nil }) {
		c.moving++
	}

	if etching != nil {
		c.runes = append(c.runes, &minedRune{id: id, terms: etching.Terms})
	}

	for _, in := range tx.TxIn {
		delete(c.balances, in.PreviousOutPoint)
	}

	for i, out := range tx.TxOut {
		op := wire.OutPoint{Hash: tx.TxHash(), Index: uint32(i)}

		if result.Outputs[i] != nil {
			c.balances[op] = result.Outputs[i]
		}

		if len(out.PkScript) == 0 || bytes.Equal(out.PkScript, spendable) {
			c.coins = append(c.coins, op)
		}
	}

	for id, amount := range result.Burned {
		require.NoError(t, c.burned.add(id, amount))
	}
}

// TestIntegrationOrd mines random transactions and compares the runes of every output, and what was
// burned, with the index of ord. It needs the ord binary in ORD_BINARY.
func TestIntegrationOrd(t *testing.T) {
	t.Parallel()

	ord := os.Getenv("ORD_BINARY")
	if ord == "" {
		t.Skip("ORD_BINARY is not set")
	}

	seed := rand.Uint64()
	t.Logf("seed %d", seed)

	var (
		node  = regtest.StartLocal(t)
		chain = &runeChain{
			rand: rand.New(rand.NewPCG(seed, 0)), balances: map[wire.OutPoint]Balances{}, burned: Balances{},
		}
	)

	mine := func(txs ...*wire.MsgTx) {
		raw := make([]string, len(txs))

		for i, tx := range txs {
			var buf bytes.Buffer
			require.NoError(t, tx.Serialize(&buf))
			raw[i] = hex.EncodeToString(buf.Bytes())
		}

		node.Call(t, "generateblock", nil, "raw(51)", raw)
	}

	// a coin without a key, split into many of no value: the transactions need no signature and no fee
	var (
		hashes []string
		first  struct {
			Tx []string `json:"tx"`
		}
	)

	node.Call(t, "generatetodescriptor", &hashes, 101, "raw(51)")
	node.Call(t, "getblock", &first, hashes[0])

	coin, err := wire.NewOutPointFromString(first.Tx[0] + ":0")
	require.NoError(t, err)

	split := wire.NewMsgTx(2)
	split.AddTxIn(wire.NewTxIn(coin, nil, nil))

	for range 500 {
		split.AddTxOut(wire.NewTxOut(0, spendable))
	}

	mine(split)
	chain.apply(t, split, RuneID{Block: uint64(node.BlockCount(t)), Tx: 1})

	for chain.moving < ordCases {
		var (
			height = uint64(node.BlockCount(t)) + 1
			txs    = make([]*wire.MsgTx, ordTxsPerBlock)
		)

		for i := range txs {
			txs[i] = chain.next(t)
			chain.apply(t, txs[i], RuneID{Block: height, Tx: uint32(i + 1)})
		}

		mine(txs...)
	}

	t.Logf("%d blocks, %d transactions with runes, %d runes, %d outputs with runes, %d cenotaphs",
		node.BlockCount(t), chain.moving, len(chain.runes), len(chain.balances), chain.cenotaphs)
	require.NotZero(t, chain.cenotaphs)
	require.NotEmpty(t, chain.balances)

	dataDir := t.TempDir()
	runOrd := func(out any, command string) {
		ctx, cancel := context.WithTimeout(t.Context(), ordTimeout)
		defer cancel()

		var stderr bytes.Buffer

		cmd := exec.CommandContext(ctx, ord, "--regtest", "--index-runes", "--no-index-inscriptions", "--data-dir", dataDir,
			"--bitcoin-rpc-url", node.RPCURL, "--bitcoin-rpc-username", node.RPCUser,
			"--bitcoin-rpc-password", node.RPCPassword, command)
		cmd.Stderr = &stderr

		data, err := cmd.Output()
		require.NoError(t, err, "ord %s: %s", command, stderr.String())
		require.NoError(t, json.Unmarshal(data, out))
	}

	names := make(map[string]RuneID, len(chain.runes))
	for _, r := range chain.runes {
		names[reservedName(r.id)] = r.id
	}

	var balances struct {
		Runes map[string]map[string]struct {
			Amount json.Number `json:"amount"`
		} `json:"runes"`
	}

	runOrd(&balances, "balances")

	want, got := map[string]string{}, map[string]string{}

	for op, b := range chain.balances {
		for id, amount := range b {
			want[op.String()+" "+id.String()] = amount.String()
		}
	}

	for name, outputs := range balances.Runes {
		id, known := names[plainName(t, name)]
		require.True(t, known, "ord has the rune %s", name)

		for op, pile := range outputs {
			got[op+" "+id.String()] = pile.Amount.String()
		}
	}

	require.Equal(t, want, got)

	var list struct {
		Runes map[string]struct {
			ID     string      `json:"id"`
			Burned json.Number `json:"burned"`
			Mints  json.Number `json:"mints"`
		} `json:"runes"`
	}

	runOrd(&list, "runes")
	require.Len(t, list.Runes, len(chain.runes))

	for _, r := range chain.runes {
		found := false

		for _, entry := range list.Runes {
			if entry.ID == r.id.String() {
				found = true

				require.Equal(t, chain.burned[r.id].String(), entry.Burned.String(), "burned of %s", r.id)
				require.Equal(t, r.mints.String(), entry.Mints.String(), "mints of %s", r.id)
			}
		}

		require.True(t, found, "ord does not have the rune %s", r.id)
	}
}

// reservedName is the name that a rune gets when its etching has none.
func reservedName(id RuneID) string {
	first, _ := ParseRune("AAAAAAAAAAAAAAAAAAAAAAAAAAA")
	n, _ := Uint128(first).Add(Uint128{Hi: id.Block >> 32, Lo: id.Block<<32 | uint64(id.Tx)})

	return Rune(n).String()
}

func plainName(t *testing.T, name string) string {
	t.Helper()

	spaced, err := ParseSpacedRune(name)
	require.NoError(t, err)

	return spaced.Rune.String()
}
