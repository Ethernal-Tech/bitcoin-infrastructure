package etching

import (
	"math"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/runes"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
)

const height = 952_000 // APEXFUSION has unlocked on mainnet

func testConfig(t *testing.T) Config {
	t.Helper()

	key, err := wallet.GenerateKey()
	require.NoError(t, err)

	addr, err := wallet.P2TRAddress(key.PublicKey(), common.NetworkMainnet)
	require.NoError(t, err)

	return Config{
		Network: common.NetworkMainnet, Name: "APEX•FUSION", Symbol: "Ⓐ", Divisibility: 8,
		Premine: runes.NewUint128(300_000_000_000_000_000), BridgingAddress: addr,
	}
}

func newEtcher(t *testing.T, config Config) *Etcher {
	t.Helper()

	key, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	e, err := New(config, key)
	require.NoError(t, err)

	return e
}

func reveal(t *testing.T, e *Etcher) (*wire.MsgTx, *wire.TxOut) {
	t.Helper()

	commit := wire.NewTxOut(5_000, e.commit)

	tx, err := e.Reveal(wire.OutPoint{Hash: chainhash.Hash{1}}, commit.Value, 2)
	require.NoError(t, err)

	return tx, commit
}

// AD-1269: the reveal etches the rune of the config, pays the asked fee rate and passes the check.
func TestReveal(t *testing.T) {
	t.Parallel()

	config := testConfig(t)
	e := newEtcher(t, config)
	tx, commit := reveal(t, e)
	require.NoError(t, e.Check(tx, commit, height-5, height))

	stone, _ := runes.Decipher(tx)
	require.Equal(t, "APEX•FUSION", runes.SpacedRune{Rune: *stone.Etching.Rune, Spacers: *stone.Etching.Spacers}.String())
	require.Equal(t, 'Ⓐ', *stone.Etching.Symbol)
	require.EqualValues(t, 8, *stone.Etching.Divisibility)
	require.Equal(t, config.Premine, *stone.Etching.Premine)
	require.Nil(t, stone.Etching.Terms)
	require.False(t, stone.Etching.Turbo)

	vsize := int64((3*tx.SerializeSizeStripped() + tx.SerializeSize() + 3) / 4)
	require.Equal(t, 2*vsize, commit.Value-tx.TxOut[0].Value-tx.TxOut[1].Value)

	// the least value leaves the postage
	need, err := e.CommitValue(2)
	require.NoError(t, err)

	tx, err = e.Reveal(wire.OutPoint{}, need, 2)
	require.NoError(t, err)
	require.EqualValues(t, txbuilder.RunePostage, tx.TxOut[0].Value)

	_, err = e.Reveal(wire.OutPoint{}, need-1, 2)
	require.ErrorIs(t, err, txbuilder.ErrInsufficientFunds)

	addr, err := e.CommitAddress()
	require.NoError(t, err)

	script, err := wallet.PkScriptFromAddress(addr, common.NetworkMainnet)
	require.NoError(t, err)
	require.True(t, e.IsCommit(wire.NewTxOut(1, script)))

	for _, rate := range []provider.FeeRate{0, -1, 1e9, provider.FeeRate(math.NaN())} {
		_, err = e.CommitValue(rate)
		require.ErrorContains(t, err, "fee rate")
	}
}

func TestInvalidConfig(t *testing.T) {
	t.Parallel()

	key, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	for name, change := range map[string]func(*Config){
		"digits in the name":   func(c *Config) { c.Name = "AP3X" },
		"no name":              func(c *Config) { c.Name = "" },
		"reserved name":        func(c *Config) { c.Name = "AAAAAAAAAAAAAAAAAAAAAAAAAAA" },
		"one letter":           func(c *Config) { c.Name = "B" },
		"no symbol":            func(c *Config) { c.Symbol = "" },
		"long symbol":          func(c *Config) { c.Symbol = "AP" },
		"no premine":           func(c *Config) { c.Premine = runes.Uint128{} },
		"divisibility":         func(c *Config) { c.Divisibility = 39 },
		"address of a network": func(c *Config) { c.Network = common.NetworkRegtest },
		"not P2TR":             func(c *Config) { c.BridgingAddress = "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4" },
	} {
		config := testConfig(t)
		change(&config)

		_, err := New(config, key)
		require.ErrorIs(t, err, ErrInvalidConfig, name)
	}
}

// AD-1269: everything that would make ord ignore the etching or read it as a cenotaph is refused.
func TestCheckRefuses(t *testing.T) {
	t.Parallel()

	restone := func(t *testing.T, tx *wire.MsgTx, change func(*runes.Runestone)) {
		t.Helper()

		stone, _ := runes.Decipher(tx)
		change(stone)

		script, err := stone.Script()
		require.NoError(t, err)

		tx.TxOut[1].PkScript = script
	}
	ptr := func(n uint32) *uint32 { return &n }

	for name, tc := range map[string]struct {
		change  func(*testing.T, *wire.MsgTx, *wire.TxOut)
		commit  int64
		height  int64
		message string
	}{
		"cenotaph": {change: func(_ *testing.T, tx *wire.MsgTx, _ *wire.TxOut) {
			tx.TxOut[1].PkScript = append(tx.TxOut[1].PkScript, txscript.OP_1)
		}, message: "cenotaph"},
		"no runestone": {change: func(_ *testing.T, tx *wire.MsgTx, _ *wire.TxOut) {
			tx.TxOut[1].PkScript = []byte{txscript.OP_RETURN}
		}, message: "does not etch"},
		"terms": {change: func(t *testing.T, tx *wire.MsgTx, _ *wire.TxOut) {
			t.Helper()
			restone(t, tx, func(s *runes.Runestone) { s.Etching.Terms = &runes.Terms{} })
		}, message: "another rune"},
		"turbo": {change: func(t *testing.T, tx *wire.MsgTx, _ *wire.TxOut) {
			t.Helper()
			restone(t, tx, func(s *runes.Runestone) { s.Etching.Turbo = true })
		}, message: "another rune"},
		"no name": {change: func(t *testing.T, tx *wire.MsgTx, _ *wire.TxOut) {
			t.Helper()
			restone(t, tx, func(s *runes.Runestone) { s.Etching.Rune = nil })
		}, message: "another rune"},
		"premine burned": {change: func(t *testing.T, tx *wire.MsgTx, _ *wire.TxOut) {
			t.Helper()
			restone(t, tx, func(s *runes.Runestone) { s.Pointer = ptr(1) })
		}, message: "verify the witness"},
		"another receiver": {change: func(_ *testing.T, tx *wire.MsgTx, _ *wire.TxOut) {
			tx.TxOut[0].PkScript[5] ^= 1
		}, message: "verify the witness"},
		"another commit value": {change: func(_ *testing.T, _ *wire.MsgTx, commit *wire.TxOut) {
			commit.Value++
		}, message: "verify the witness"},
		"no script": {change: func(_ *testing.T, tx *wire.MsgTx, _ *wire.TxOut) {
			tx.TxIn[0].Witness = nil
		}, message: "one input with a script"},
		"no commitment": {change: func(_ *testing.T, tx *wire.MsgTx, _ *wire.TxOut) {
			tx.TxIn[0].Witness[1] = tx.TxIn[0].Witness[1][8:]
		}, message: "commitment"},
		"commit is not P2TR": {change: func(_ *testing.T, _ *wire.MsgTx, commit *wire.TxOut) {
			commit.PkScript = []byte{txscript.OP_1}
		}, message: "not a P2TR"},
		"commit too young": {commit: height - 4, message: "5 confirmations"},
		"name locked":      {commit: 860_000, height: 870_000, message: "locked"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			e := newEtcher(t, testConfig(t))
			tx, commit := reveal(t, e)

			if tc.change != nil {
				tc.change(t, tx, commit)
			}

			at, commitAt := tc.height, tc.commit
			if at == 0 {
				at = height
			}

			if commitAt == 0 {
				commitAt = at - 5
			}

			err := e.Check(tx, commit, commitAt, at)
			require.ErrorIs(t, err, ErrUnsafeEtching)
			require.ErrorContains(t, err, tc.message)
		})
	}
}
