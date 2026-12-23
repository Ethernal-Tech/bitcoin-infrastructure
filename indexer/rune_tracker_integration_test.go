//go:build integration

package indexer_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/runes"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/testutil/regtest"
)

// openAddress is an address that anyone can spend from: its witness script is only the opcode.
type openAddress struct {
	addr    string
	script  []byte
	witness wire.TxWitness
}

func newOpenAddress(t *testing.T, opcode byte) openAddress {
	t.Helper()

	hash := sha256.Sum256([]byte{opcode})

	addr, err := address.NewAddressWitnessScriptHash(hash[:], &chaincfg.RegressionNetParams)
	require.NoError(t, err)

	script, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)

	return openAddress{addr: addr.EncodeAddress(), script: script, witness: wire.TxWitness{{opcode}}}
}

// AD-1266: etching, payout, return, over-claiming edict, transfer without a runestone and cenotaph on
// Bitcoin Core. The balances are compared with the expected ones, and with those of ord when
// ORD_BINARY is set. Then confirmed blocks are replaced.
func TestIntegrationRuneTracker(t *testing.T) {
	t.Parallel()

	var (
		node     = privateNode(t)
		bridging = newOpenAddress(t, txscript.OP_1)
		user     = newOpenAddress(t, txscript.OP_2)
		fee      = newOpenAddress(t, txscript.OP_3)
		hashes   []string
		first    struct {
			Tx []string `json:"tx"`
		}
	)

	mine := func(tx *wire.MsgTx) int64 {
		var buf bytes.Buffer

		require.NoError(t, tx.Serialize(&buf))
		node.Call(t, "generateblock", nil, "raw(51)", []string{hex.EncodeToString(buf.Bytes())})

		return node.BlockCount(t)
	}

	// spend builds a transaction that needs no signature
	spend := func(from openAddress, inputs []wire.OutPoint, stone *wire.TxOut, to ...openAddress) *wire.MsgTx {
		tx := wire.NewMsgTx(2)

		for i := range inputs {
			tx.AddTxIn(wire.NewTxIn(&inputs[i], nil, from.witness))
		}

		for _, out := range to {
			tx.AddTxOut(wire.NewTxOut(0, out.script))
		}

		if stone != nil {
			tx.AddTxOut(stone)
		}

		return tx
	}
	output := func(tx *wire.MsgTx, vout uint32) wire.OutPoint { return wire.OutPoint{Hash: tx.TxHash(), Index: vout} }

	node.Call(t, "generatetodescriptor", &hashes, 101, "raw(51)")
	node.Call(t, "getblock", &first, hashes[0])

	coinbase, err := wire.NewOutPointFromString(first.Tx[0] + ":0")
	require.NoError(t, err)

	etch := spend(openAddress{}, []wire.OutPoint{*coinbase},
		stoneOut(t, runes.Runestone{Etching: &runes.Etching{Premine: ptrTo(runes.NewUint128(runeSupply))}}), bridging)
	etchHeight := mine(etch)
	id := runes.RuneID{Block: uint64(etchHeight), Tx: 1}

	stone := func(amount uint64, change *uint32) *wire.TxOut {
		return stoneOut(t, runes.Runestone{Edicts: []runes.Edict{edictOf(id, amount, 0)}, Pointer: change})
	}

	payout := spend(bridging, []wire.OutPoint{output(etch, 0)}, stone(300, ptrTo(uint32(1))), user, bridging)
	mine(payout)

	back := spend(user, []wire.OutPoint{output(payout, 0)}, stone(100, ptrTo(uint32(1))), bridging, user)
	mine(back)

	plain := spend(user, []wire.OutPoint{output(back, 1)}, nil, user)
	mine(plain)

	over := spend(user, []wire.OutPoint{output(plain, 0)}, stone(50_000, ptrTo(uint32(1))), bridging, user)
	overHeight := mine(over)

	cenotaph := spend(bridging, []wire.OutPoint{output(back, 0)},
		wire.NewTxOut(0, []byte{txscript.OP_RETURN, txscript.OP_13, txscript.OP_DATA_2, 126, 0}), bridging)
	tip := mine(cenotaph)

	config := testConfig(bridging.addr, fee.addr)
	config.StartHeight = etchHeight
	config.ConfirmationBlockCount = 1
	config.DeepReorgPolicy = indexer.DeepReorgRevert
	config.Rune = &indexer.RuneTrackerConfig{ID: id, BridgingAddresses: []string{bridging.addr}}

	h := start(t, newClient(t, node), config, dbPath(t))
	dataDir := t.TempDir()

	requireState := func(height int64, burned, bridged uint64, want map[string]string) {
		t.Helper()

		waitConfirmed(t, h.db, height)
		requireNoFatal(t, h)

		supply, err := indexer.GetRuneSupply(h.db, []string{bridging.addr}, height)
		require.NoError(t, err)
		require.Equal(t, runes.NewUint128(burned), supply.Burned)
		require.Equal(t, runes.NewUint128(bridged), supply.Bridging)
		require.Equal(t, runes.NewUint128(runeSupply-burned-bridged), supply.Circulating)

		outpoints, err := h.db.GetRuneOutpoints()
		require.NoError(t, err)

		got := map[string]string{}
		for _, o := range outpoints {
			got[o.Outpoint().String()] = o.Amount.String()
		}

		require.Equal(t, want, got)
		requireOrdAgrees(t, node, dataDir, got, supply.Burned)
	}

	requireState(tip, 100, runeSupply-100, map[string]string{
		output(payout, 1).String(): "999700", output(over, 0).String(): "200",
	})

	// the blocks with the last two transactions are replaced
	replaceFrom(t, node, overHeight, 3)
	requireState(overHeight+2, 0, runeSupply-200, map[string]string{
		output(payout, 1).String(): "999700", output(back, 0).String(): "100", output(plain, 0).String(): "200",
	})
}

// requireOrdAgrees compares the outputs of the only rune of the chain, and what was burned, with ord.
func requireOrdAgrees(
	t *testing.T, node *regtest.Node, dataDir string, want map[string]string, burned runes.Uint128,
) {
	t.Helper()

	var balances regtest.OrdBalances
	if !node.Ord(t, dataDir, &balances, "balances") {
		t.Log("ORD_BINARY is not set: not compared with ord")

		return
	}

	got := map[string]string{}

	for _, outputs := range balances.Runes {
		for op, pile := range outputs {
			got[op] = pile.Amount.String()
		}
	}

	require.Equal(t, want, got)

	var list regtest.OrdRunes

	node.Ord(t, dataDir, &list, "runes")
	require.Len(t, list.Runes, 1)

	for _, entry := range list.Runes {
		require.Equal(t, burned.String(), entry.Burned.String())
	}
}
