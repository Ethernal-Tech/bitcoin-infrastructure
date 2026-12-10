//go:build integration

package wallet_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/testutil/regtest"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
)

// fundScript pays sats to the script's address from the test's own wallet, mines it, and
// returns the outpoint and the output.
func fundScript(
	t *testing.T, node *regtest.Node, script *wallet.MultiATaprootScript, sats int64,
) (wire.OutPoint, *wire.TxOut) {
	t.Helper()

	addr, err := script.Address(common.NetworkRegtest)
	require.NoError(t, err)

	var txid string

	node.WalletCall(t, "sendtoaddress", &txid, addr, regtest.FormatBTC(sats))
	node.Mine(t, 1)

	var funding struct {
		Hex string `json:"hex"`
	}

	node.WalletCall(t, "gettransaction", &funding, txid)

	raw, err := hex.DecodeString(funding.Hex)
	require.NoError(t, err)

	var tx wire.MsgTx

	require.NoError(t, tx.Deserialize(bytes.NewReader(raw)))

	for i, out := range tx.TxOut {
		if bytes.Equal(out.PkScript, script.PkScript()) {
			hash := tx.TxHash()

			return *wire.NewOutPoint(&hash, uint32(i)), out
		}
	}

	require.FailNow(t, "funding transaction has no output to the script")

	return wire.OutPoint{}, nil
}

type mempoolResult struct {
	Allowed      bool   `json:"allowed"`
	VSize        int    `json:"vsize"`
	RejectReason string `json:"reject-reason"`
}

func testAccept(t *testing.T, node *regtest.Node, tx *wire.MsgTx) mempoolResult {
	t.Helper()

	var buf bytes.Buffer

	require.NoError(t, tx.Serialize(&buf))

	var results []mempoolResult

	node.Call(t, "testmempoolaccept", &results, []string{hex.EncodeToString(buf.Bytes())})
	require.Len(t, results, 1)

	return results[0]
}

// TestIntegrationAssembledBatchConfirmsOnRegtest signs a batch with 7 validators, assembles b
// from 5-of-7 witnesses that arrive in random order (one of them garbage) and checks that
// Bitcoin Core accepts and mines it, accepts the assembled cancel_b on its own, and rejects
// both with one signature fewer.
func TestIntegrationAssembledBatchConfirmsOnRegtest(t *testing.T) {
	t.Parallel()

	const (
		validators = 7
		quorum     = 5
	)

	node := regtest.Start(t)
	wallets := newWallets(t, validators)
	bridge := scriptOf(t, multiSigKeys(wallets))
	fee := scriptOf(t, feeKeys(wallets))
	require.Equal(t, quorum, bridge.K())

	node.Fund(t, node.NewAddress(t), 5_000_000)

	bridgeOut1, bridgeTxOut1 := fundScript(t, node, bridge, 300_000)
	bridgeOut2, bridgeTxOut2 := fundScript(t, node, bridge, 200_000)
	feeOut, feeTxOut := fundScript(t, node, fee, 100_000)

	receiver, err := wallet.PkScriptFromAddress(node.NewAddress(t), common.NetworkRegtest)
	require.NoError(t, err)

	// b: two bridging inputs and the fee input; 450,000 to the receiver, the rest back to the two
	// addresses, 4,000 sats of network fee
	tx := wire.NewMsgTx(wallet.BatchTxVersion)

	for _, out := range []wire.OutPoint{bridgeOut1, feeOut, bridgeOut2} {
		in := wire.NewTxIn(&out, nil, nil)
		in.Sequence = 0xfffffffd

		tx.AddTxIn(in)
	}

	tx.AddTxOut(wire.NewTxOut(450_000, receiver))
	tx.AddTxOut(wire.NewTxOut(49_000, bridge.PkScript()))
	tx.AddTxOut(wire.NewTxOut(97_000, fee.PkScript()))

	// cancel_b gives the fee input back to the fee address; it is final already (locktime = tip)
	cancel := wire.NewMsgTx(wallet.BatchTxVersion)
	cancelIn := wire.NewTxIn(&feeOut, nil, nil)
	cancelIn.Sequence = 0xfffffffd

	cancel.AddTxIn(cancelIn)
	cancel.AddTxOut(wire.NewTxOut(98_000, fee.PkScript()))

	cancel.LockTime = uint32(node.BlockCount(t))

	batch := &wallet.Batch{
		Tx:      tx,
		Amounts: []int64{bridgeTxOut1.Value, feeTxOut.Value, bridgeTxOut2.Value},
		Groups:  []wallet.InputGroup{wallet.GroupBridging, wallet.GroupFee, wallet.GroupBridging},
		Bridge:  bridge,
		Fee:     fee,
		Cancel:  cancel,
	}

	// the validators work from the record, not from the builder's objects
	record, err := wallet.EncodeBatch(batch)
	require.NoError(t, err)

	decoded, err := wallet.DecodeBatch(record)
	require.NoError(t, err)

	rng := rand.New(rand.NewPCG(42, 43))

	payments := make([]*wallet.BitcoinKeyWitness, 0, validators)
	fees := make([]*wallet.BitcoinKeyWitness, 0, validators)

	for _, w := range wallets {
		payment, feeWitness, err := wallet.CreateTxWitness(decoded, w)
		require.NoError(t, err)

		raw, err := payment.Encode()
		require.NoError(t, err)
		require.NoError(t, wallet.VerifyBatchWitness(record, raw, w.MultiSig.PublicKey()))

		payments = append(payments, payment)
		fees = append(fees, feeWitness)
	}

	// The validator at position 0 of the bridging script is the one the assembly prefers; its
	// signature for input 0 is damaged, so the assembly must skip it and use the other five.
	// Fee witnesses come from five random validators, whatever their positions.
	first := 0

	for i, w := range wallets {
		if bridge.KeyIndex(w.MultiSig.PublicKey()) == 0 {
			first = i
		}
	}

	damaged := *payments[first]
	damaged.Signatures = append([]wallet.InputSignature(nil), damaged.Signatures...)
	damaged.Signatures[0].Signature[20] ^= 1

	var received []*wallet.BitcoinKeyWitness

	for i := range wallets {
		if i != first {
			received = append(received, payments[i])
		}
	}

	received = shuffledWitnesses(rng, received)[:quorum]
	received = append(received, &damaged)

	for _, i := range rng.Perm(validators)[:quorum] {
		received = append(received, fees[i])
	}

	received = shuffledWitnesses(rng, received)

	signed, err := wallet.AssembleTxWitnesses(decoded, received)
	require.NoError(t, err)

	signedCancel, err := wallet.AssembleCancelWitnesses(decoded, received)
	require.NoError(t, err)

	require.Equal(t, batch.TxHash(), signed.TxHash())

	// one signature fewer for one input: Core rejects it, and so does the assembly
	short := signed.Copy()

	for i := range short.TxIn[2].Witness[:validators] {
		if len(short.TxIn[2].Witness[i]) > 0 {
			short.TxIn[2].Witness[i] = []byte{}

			break
		}
	}

	require.False(t, testAccept(t, node, short).Allowed, "k-1 signatures must be rejected")

	_, err = wallet.AssembleTxWitnesses(decoded, slices.Concat(payments[:quorum-1], fees[:quorum]))
	require.ErrorIs(t, err, wallet.ErrNotEnoughSignatures)

	// the assembled cancel_b is valid on its own while b is unspent
	res := testAccept(t, node, signedCancel)
	require.True(t, res.Allowed, "cancel_b: %s", res.RejectReason)

	// the size the batch predicts is the one Core measures
	predicted, predictedCancel, err := decoded.SignedVSize()
	require.NoError(t, err)
	require.Equal(t, predictedCancel, res.VSize, "cancel_b vsize")

	res = testAccept(t, node, signed)
	require.True(t, res.Allowed, "b: %s", res.RejectReason)
	require.Equal(t, predicted, res.VSize, "b vsize")

	var sent string

	var buf bytes.Buffer

	require.NoError(t, signed.Serialize(&buf))
	node.Call(t, "sendrawtransaction", &sent, hex.EncodeToString(buf.Bytes()))
	require.Equal(t, batch.TxHash().String(), sent)

	node.Mine(t, 1)

	var confirmed struct {
		Confirmations int64 `json:"confirmations"`
	}

	node.WalletCall(t, "gettransaction", &confirmed, sent)
	require.GreaterOrEqual(t, confirmed.Confirmations, int64(1), "b is confirmed")

	// the bridging change is a new output of the bridging address, spendable by the same script
	var utxo struct {
		Value json.Number `json:"value"`
	}

	node.Call(t, "gettxout", &utxo, sent, 1)
	require.Equal(t, "0.00049000", utxo.Value.String())

	// b spent the fee input, so cancel_b can no longer be mined
	res = testAccept(t, node, signedCancel)
	require.False(t, res.Allowed)
	require.Equal(t, "missing-inputs", res.RejectReason)
}

func shuffledWitnesses(rng *rand.Rand, in []*wallet.BitcoinKeyWitness) []*wallet.BitcoinKeyWitness {
	out := append([]*wallet.BitcoinKeyWitness(nil), in...)
	rng.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })

	return out
}
