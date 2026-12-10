//go:build integration

package sendtx_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"testing"
	"time"

	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/sendtx"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/testutil/regtest"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
)

const (
	utxoSats             = 150_000
	feeRate              = provider.FeeRate(3)
	maxVSizeDiffPerInput = 1 // tolerance of the size estimate per input, in vbytes
)

type regtestEnv struct {
	node       *regtest.Node
	prov       *provider.BitcoindClient
	bridgeAddr string
	bridge     []byte
}

func newRegtestEnv(t *testing.T) *regtestEnv {
	t.Helper()

	node := regtest.Start(t)

	// bitcoind runs one scantxoutset at a time. On the node CI shares between packages, the
	// parallel subtests here and other packages' tests scan at the same moment, so GetUtxos
	// needs a long "scan already in progress" retry budget (about 30 s).
	prov, err := provider.NewBitcoindClient(provider.BitcoindConfig{
		Network: "regtest",
		URL:     node.RPCURL, User: node.RPCUser, Password: node.RPCPassword,
		Retry: provider.RetryConfig{RetryCount: 120, RetryWait: 250 * time.Millisecond},
	})
	require.NoError(t, err)

	// The bridge address is the real one: a Taproot multi_a address of four keys.
	keys := make([]wallet.XOnlyPubKey, 4)
	for i := range keys {
		key, err := wallet.GenerateKey()
		require.NoError(t, err)

		keys[i] = key.PublicKey()
	}

	script, err := wallet.NewBridgeMultiATaprootScript(keys)
	require.NoError(t, err)

	addr, err := script.Address(common.NetworkRegtest)
	require.NoError(t, err)

	return &regtestEnv{node: node, prov: prov, bridgeAddr: addr, bridge: script.PkScript()}
}

// userAddress returns a new address of the test wallet, which holds its key and signs for it.
func (e *regtestEnv) userAddress(t *testing.T, addrType string) (string, []byte) {
	t.Helper()

	addr, script, _ := e.userAddressWithRedeem(t, addrType)

	return addr, script
}

// userAddressWithRedeem is userAddress that also returns the redeem script of a P2SH-P2WPKH
// ("p2sh-segwit") address, from the wallet.
func (e *regtestEnv) userAddressWithRedeem(t *testing.T, addrType string) (string, []byte, []byte) {
	t.Helper()

	var addr string

	e.node.WalletCall(t, "getnewaddress", &addr, "", addrType)

	script, err := wallet.PkScriptFromAddress(addr, common.NetworkRegtest)
	require.NoError(t, err)

	if addrType != "p2sh-segwit" {
		return addr, script, nil
	}

	var info struct {
		Embedded struct {
			ScriptPubKey string `json:"scriptPubKey"`
		} `json:"embedded"`
	}

	e.node.WalletCall(t, "getaddressinfo", &info, addr)

	redeem, err := hex.DecodeString(info.Embedded.ScriptPubKey)
	require.NoError(t, err)

	return addr, script, redeem
}

// signAndBroadcast has the node's wallet sign the PSBT, extracts the transaction with btcd,
// broadcasts it through the provider and mines it. It returns the transaction as mined.
func (e *regtestEnv) signAndBroadcast(t *testing.T, tx *sendtx.Tx) *wire.MsgTx {
	t.Helper()

	b64, err := tx.Base64()
	require.NoError(t, err)

	var processed struct {
		PSBT     string `json:"psbt"`
		Complete bool   `json:"complete"`
	}

	e.node.WalletCall(t, "walletprocesspsbt", &processed, b64, true, "DEFAULT", true, false)
	require.NotEmpty(t, processed.PSBT)

	signed, err := psbt.NewFromRawBytes(bytes.NewReader([]byte(processed.PSBT)), true)
	require.NoError(t, err)
	require.NoError(t, psbt.MaybeFinalizeAll(signed))
	require.True(t, signed.IsComplete(), "the wallet could not sign every input")

	final, err := psbt.Extract(signed)
	require.NoError(t, err)

	txid, err := e.prov.Broadcast(context.Background(), final)
	require.NoError(t, err)
	require.Equal(t, final.TxHash(), txid)

	// On a node other tests share, another test can mine the transaction before this check, and
	// a block mined here can lose to a concurrent block on the same parent. So the transaction
	// must be known (mempool or already confirmed), and blocks are mined until it confirms.
	status, err := e.prov.GetTxStatus(context.Background(), txid)
	require.NoError(t, err)
	require.Contains(t, []provider.TxState{provider.TxStateMempool, provider.TxStateConfirmed}, status.State)

	const maxBlocks = 10

	for range maxBlocks {
		if status.State == provider.TxStateConfirmed {
			break
		}

		e.node.Mine(t, 1)

		status, err = e.prov.GetTxStatus(context.Background(), txid)
		require.NoError(t, err)
	}

	require.Equal(t, provider.TxStateConfirmed, status.State, "not confirmed after %d blocks", maxBlocks)

	mined, err := e.prov.GetTx(context.Background(), txid)
	require.NoError(t, err)
	require.Equal(t, txid, mined.TxHash())

	return mined
}

// vsize is the virtual size of a signed transaction: weight / 4 rounded up.
func vsize(tx *wire.MsgTx) int {
	weight := tx.SerializeSizeStripped()*3 + tx.SerializeSize()

	return (weight + 3) / 4
}

// requireEstimateMatches checks the size estimate and the fee against the signed transaction: the
// estimate is never below the real size, at most maxVSizeDiffPerInput per input above it (it assumes the
// longest ECDSA signature), and so the fee paid is never below feeRate times the real size.
func requireEstimateMatches(t *testing.T, planned *sendtx.Tx, signed *wire.MsgTx) {
	t.Helper()

	actual := vsize(signed)
	t.Logf("%d inputs: estimated %d vB, signed %d vB, fee %d sat at %v sat/vB",
		len(signed.TxIn), planned.VSize, actual, planned.Fee, planned.FeeRate)
	require.GreaterOrEqual(t, planned.VSize, actual, "estimate below the real vsize %d", actual)
	require.LessOrEqual(t, planned.VSize-actual, maxVSizeDiffPerInput*len(signed.TxIn)+1,
		"estimate %d too far above the real vsize %d", planned.VSize, actual)
	require.GreaterOrEqual(t, float64(planned.Fee), float64(actual)*float64(planned.FeeRate),
		"fee %d is below %v sat/vB for %d vB", planned.Fee, planned.FeeRate, actual)
}

func fundUser(t *testing.T, e *regtestEnv, addr string, amounts ...int64) {
	t.Helper()

	for _, a := range amounts {
		e.node.Fund(t, addr, a)
	}
}

// TestIntegrationDepositBuildSignBroadcastDecode builds the deposit PSBT, has a wallet sign it,
// broadcasts it to a node that applies the standardness rules, and decodes the mined transaction
// with the oracle's parser.
func TestIntegrationDepositBuildSignBroadcastDecode(t *testing.T) {
	t.Parallel()

	receivers := map[string]sendtx.Receiver{
		"evm":     evmReceiver(),
		"solana":  solanaReceiver(),
		"cardano": cardanoReceiver(sendtx.MaxCardanoReceiverLen),
	}

	for _, addrType := range []string{"bech32", "bech32m", "p2sh-segwit"} { // P2WPKH, P2TR, nested
		for name, receiver := range receivers {
			t.Run(addrType+"/"+name, func(t *testing.T) {
				t.Parallel()

				e := newRegtestEnv(t)
				userAddr, userScript, redeem := e.userAddressWithRedeem(t, addrType)
				fundUser(t, e, userAddr, utxoSats, utxoSats)

				dto := sendtx.BridgingTxDto{
					Network:            common.NetworkRegtest,
					SenderAddr:         userAddr,
					SenderRedeemScript: redeem,
					BridgeAddr:         e.bridgeAddr,
					DstChainID:         4,
					Receiver:           receiver,
					Amount:             250_000,
					BridgingFee:        10_000,
					OperationFee:       2_500,
					FeeRate:            feeRate,
				}

				// V = 262,500 needs both 150,000 UTXOs.
				planned, err := sendtx.CreateBridgingTx(context.Background(), e.prov, dto)
				require.NoError(t, err)
				require.Len(t, planned.Packet.UnsignedTx.TxIn, 2)

				mined := e.signAndBroadcast(t, planned)
				requireEstimateMatches(t, planned, mined)

				// The oracle side: refund script from the first input's prevout.
				prev, err := e.prov.GetTx(context.Background(), mined.TxIn[0].PreviousOutPoint.Hash)
				require.NoError(t, err)

				prevScript := prev.TxOut[mined.TxIn[0].PreviousOutPoint.Index].PkScript

				dep, err := sendtx.ParseDeposit(mined, [][]byte{e.bridge}, prevScript)
				require.NoError(t, err)
				require.Equal(t, sendtx.TypeBridge, dep.Note.Type)
				require.EqualValues(t, 4, dep.Note.DestChainID)
				require.Equal(t, receiver, dep.Note.Receiver)
				require.EqualValues(t, 10_000, dep.Note.BridgingFee)
				require.EqualValues(t, 2_500, dep.Note.OperationFee)
				require.EqualValues(t, 262_500, dep.Value)
				require.EqualValues(t, 250_000, dep.BridgedAmount)
				require.Equal(t, userScript, dep.RefundScript)

				// The change came back to the user and the bridge got exactly V.
				require.Equal(t, 0, dep.BridgeOutput)
				require.Equal(t, userScript, mined.TxOut[planned.ChangeIndex].PkScript)
				require.EqualValues(t, 2*utxoSats-262_500-planned.Fee, mined.TxOut[planned.ChangeIndex].Value)

				// The bridge address now holds V.
				utxos, err := e.prov.GetUtxos(context.Background(), e.bridgeAddr)
				require.NoError(t, err)
				require.Len(t, utxos, 1)
				require.EqualValues(t, 262_500, utxos[0].Value)
			})
		}
	}
}

// TestIntegrationDepositNoFeeEstimateOnFreshChain: a fresh regtest chain has no fee estimate, so
// without an explicit rate the provider's answer is ErrNoFeeEstimate and nothing is built.
func TestIntegrationDepositNoFeeEstimateOnFreshChain(t *testing.T) {
	t.Parallel()

	e := newRegtestEnv(t)
	userAddr, _ := e.userAddress(t, "bech32")
	fundUser(t, e, userAddr, utxoSats)

	_, err := sendtx.CreateBridgingTx(context.Background(), e.prov, sendtx.BridgingTxDto{
		Network: common.NetworkRegtest, SenderAddr: userAddr, BridgeAddr: e.bridgeAddr,
		DstChainID: 4, Receiver: evmReceiver(), Amount: 100_000,
	})
	require.ErrorIs(t, err, provider.ErrNoFeeEstimate)
}

// TestIntegrationFundDeposit sends a fund deposit.
func TestIntegrationFundDeposit(t *testing.T) {
	t.Parallel()

	e := newRegtestEnv(t)
	userAddr, userScript := e.userAddress(t, "bech32")
	fundUser(t, e, userAddr, utxoSats)

	planned, err := sendtx.CreateFundTx(context.Background(), e.prov, sendtx.BridgingTxDto{
		Network: common.NetworkRegtest, SenderAddr: userAddr, BridgeAddr: e.bridgeAddr,
		DstChainID: 4, Receiver: cardanoReceiver(29), Amount: 100_000, FeeRate: feeRate,
	})
	require.NoError(t, err)

	mined := e.signAndBroadcast(t, planned)
	requireEstimateMatches(t, planned, mined)

	dep, err := sendtx.ParseDeposit(mined, [][]byte{e.bridge}, userScript)
	require.NoError(t, err)
	require.Equal(t, sendtx.TypeFund, dep.Note.Type)
	require.EqualValues(t, 100_000, dep.BridgedAmount)
}

// TestIntegrationSendTx is the generic helper used to fund accounts in end-to-end tests. The
// transaction carries an 80-byte OP_RETURN, which needs OP_PUSHDATA1, and the node relays it.
func TestIntegrationSendTx(t *testing.T) {
	t.Parallel()

	for _, addrType := range []string{"bech32", "bech32m"} {
		t.Run(addrType, func(t *testing.T) {
			t.Parallel()

			e := newRegtestEnv(t)
			userAddr, userScript := e.userAddress(t, addrType)
			fundUser(t, e, userAddr, utxoSats)

			payeeAddr, payeeScript := e.userAddress(t, "bech32m")
			data := bytes.Repeat([]byte{0x7}, sendtx.MaxNoteSize)

			planned, err := sendtx.CreateSendTx(context.Background(), e.prov, sendtx.SendTxDto{
				Network:    common.NetworkRegtest,
				SenderAddr: userAddr,
				Receivers:  []sendtx.SendReceiver{{Addr: payeeAddr, Amount: 123_456}},
				Data:       data,
				FeeRate:    feeRate,
			})
			require.NoError(t, err)

			mined := e.signAndBroadcast(t, planned)
			requireEstimateMatches(t, planned, mined)

			require.Equal(t, payeeScript, mined.TxOut[0].PkScript)
			require.EqualValues(t, 123_456, mined.TxOut[0].Value)

			payload, err := sendtx.ExtractNotePayload(mined.TxOut[1].PkScript)
			require.NoError(t, err)
			require.Equal(t, hex.EncodeToString(data), hex.EncodeToString(payload))
			require.Equal(t, userScript, mined.TxOut[2].PkScript)

			utxos, err := e.prov.GetUtxos(context.Background(), payeeAddr)
			require.NoError(t, err)
			require.Len(t, utxos, 1)
			require.EqualValues(t, 123_456, utxos[0].Value)
		})
	}
}
