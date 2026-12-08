//go:build integration

package wallet_test

import (
	"bytes"
	"encoding/hex"
	"testing"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/testutil/regtest"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
)

const (
	fundAmount = 200_000
	spendFee   = 1_000
)

func newWallets(t *testing.T, n int) []*wallet.Wallet {
	t.Helper()

	wallets := make([]*wallet.Wallet, n)

	for i := range wallets {
		w, err := wallet.GenerateWallet()
		require.NoError(t, err)

		wallets[i] = w
	}

	return wallets
}

func scriptOf(t *testing.T, keys []*wallet.Key) *wallet.MultiATaprootScript {
	t.Helper()

	pubs := make([]wallet.XOnlyPubKey, len(keys))
	for i, k := range keys {
		pubs[i] = k.PublicKey()
	}

	script, err := wallet.NewBridgeMultiATaprootScript(pubs)
	require.NoError(t, err)

	return script
}

func multiSigKeys(ws []*wallet.Wallet) []*wallet.Key {
	keys := make([]*wallet.Key, len(ws))
	for i, w := range ws {
		keys[i] = w.MultiSig
	}

	return keys
}

func feeKeys(ws []*wallet.Wallet) []*wallet.Key {
	keys := make([]*wallet.Key, len(ws))
	for i, w := range ws {
		keys[i] = w.Fee
	}

	return keys
}

// TestIntegrationDeriveAddressesMatchBitcoinCore checks that the bridging and the fee address
// are the ones Bitcoin Core derives from the descriptor tr(NUMS,multi_a(k,keys...)).
func TestIntegrationDeriveAddressesMatchBitcoinCore(t *testing.T) {
	t.Parallel()

	node := regtest.Start(t)

	for _, n := range []int{4, 7, 10, 20} {
		wallets := newWallets(t, n)

		for name, keys := range map[string][]*wallet.Key{"multisig": multiSigKeys(wallets), "fee": feeKeys(wallets)} {
			script := scriptOf(t, keys)

			var info struct {
				Descriptor string `json:"descriptor"`
			}

			node.Call(t, "getdescriptorinfo", &info, script.Descriptor())

			var derived []string

			node.Call(t, "deriveaddresses", &derived, info.Descriptor)
			require.Len(t, derived, 1)

			got, err := script.Address(common.NetworkRegtest)
			require.NoError(t, err)
			require.Equal(t, derived[0], got, "n=%d %s", n, name)
		}
	}
}

// TestIntegrationSpendMultiATaprootScript funds the k-of-n addresses on regtest and spends
// them through the script path with k signatures made by the wallet; Bitcoin Core must accept
// the spend and mine it, and reject one signature fewer.
func TestIntegrationSpendMultiATaprootScript(t *testing.T) {
	// The cases run one after the other: they fund from one shared funder wallet, and
	// concurrent funding from it can fail with "Insufficient funds".
	shared := regtest.Start(t)

	for _, tc := range []struct {
		n    int
		keys func([]*wallet.Wallet) []*wallet.Key
		name string
	}{
		{4, multiSigKeys, "bridging n=4"},
		{4, feeKeys, "fee n=4"},
		{7, multiSigKeys, "bridging n=7"},
		{20, multiSigKeys, "bridging n=20"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := regtest.Attach(t, shared.RPCURL, shared.RPCUser, shared.RPCPassword)
			wallets := newWallets(t, tc.n)
			keys := tc.keys(wallets)
			script := scriptOf(t, keys)

			spendAndCheck(t, node, keys, script)
		})
	}
}

func spendAndCheck(t *testing.T, node *regtest.Node, keys []*wallet.Key, script *wallet.MultiATaprootScript) {
	t.Helper()

	addr, err := script.Address(common.NetworkRegtest)
	require.NoError(t, err)

	// the test's own wallet pays the script address, so its gettransaction can return the tx
	node.Fund(t, node.NewAddress(t), 1_000_000)

	var txid string

	node.WalletCall(t, "sendtoaddress", &txid, addr, regtest.FormatBTC(fundAmount))
	node.Mine(t, 1)

	var funding struct {
		Hex string `json:"hex"`
	}

	node.WalletCall(t, "gettransaction", &funding, txid)

	var fundingTx wire.MsgTx

	raw, err := hex.DecodeString(funding.Hex)
	require.NoError(t, err)
	require.NoError(t, fundingTx.Deserialize(bytes.NewReader(raw)))

	vout := -1

	for i, out := range fundingTx.TxOut {
		if bytes.Equal(out.PkScript, script.PkScript()) {
			vout = i
		}
	}

	require.NotEqual(t, -1, vout, "funding tx has no output to %s", addr)
	require.EqualValues(t, fundAmount, fundingTx.TxOut[vout].Value)

	destination := node.NewAddress(t)
	destScript, err := wallet.PkScriptFromAddress(destination, common.NetworkRegtest)
	require.NoError(t, err)

	fundingHash := fundingTx.TxHash()

	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&fundingHash, uint32(vout)), nil, nil))
	tx.AddTxOut(wire.NewTxOut(fundAmount-spendFee, destScript))

	prevouts := []*wire.TxOut{fundingTx.TxOut[vout]}

	// sign with the first k keys of the validator order
	k := script.K()
	sigs := make(map[int][]byte, k)

	for _, key := range keys[:k] {
		sig, err := key.SignTapscript(tx, prevouts, 0, script)
		require.NoError(t, err)

		sigs[script.KeyIndex(key.PublicKey())] = sig
	}

	witness, err := script.Witness(sigs)
	require.NoError(t, err)

	// one signature fewer: swap one for an empty item, the interpreter must reject it
	short := make([][]byte, len(witness))
	copy(short, witness)

	for i := range short[:len(short)-2] {
		if len(short[i]) > 0 {
			short[i] = []byte{}

			break
		}
	}

	require.False(t, testMempoolAccept(t, node, tx, short), "k-1 signatures must be rejected")
	require.True(t, testMempoolAccept(t, node, tx, witness), "k signatures must be accepted")

	signed := tx.Copy()
	signed.TxIn[0].Witness = witness

	var buf bytes.Buffer

	require.NoError(t, signed.Serialize(&buf))

	var sent string

	node.Call(t, "sendrawtransaction", &sent, hex.EncodeToString(buf.Bytes()))
	require.Equal(t, signed.TxHash().String(), sent)

	node.Mine(t, 1)

	var confirmed struct {
		Confirmations int64 `json:"confirmations"`
	}

	node.WalletCall(t, "gettransaction", &confirmed, sent)
	require.GreaterOrEqual(t, confirmed.Confirmations, int64(1))
}

func testMempoolAccept(t *testing.T, node *regtest.Node, tx *wire.MsgTx, witness [][]byte) bool {
	t.Helper()

	signed := tx.Copy()
	signed.TxIn[0].Witness = witness

	var buf bytes.Buffer

	require.NoError(t, signed.Serialize(&buf))

	var results []struct {
		Allowed bool `json:"allowed"`
	}

	node.Call(t, "testmempoolaccept", &results, []string{hex.EncodeToString(buf.Bytes())})
	require.Len(t, results, 1)

	return results[0].Allowed
}
