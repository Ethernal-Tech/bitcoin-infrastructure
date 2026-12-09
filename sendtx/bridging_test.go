package sendtx_test

import (
	"bytes"
	"context"
	"errors"
	"math"
	"testing"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/sendtx"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
)

type bridgingFixture struct {
	dto        sendtx.BridgingTxDto
	prov       *fakeProvider
	userScript []byte
	bridge     []byte
	tapKey     []byte // internal key of a p2tr sender
}

func newBridgingFixture(t *testing.T, kind string) bridgingFixture {
	t.Helper()

	bridgeAddr, bridgeScript := testAddr(t, "p2tr", "bridge")

	var (
		userAddr         string
		userScript       []byte
		tapKey, redeemer []byte
	)

	switch kind {
	case "p2tr":
		userAddr, userScript, tapKey = taprootPair(t, "user")
	case "p2sh":
		userAddr, userScript, redeemer = nestedAddr(t, "user")
	default:
		userAddr, userScript = testAddr(t, kind, "user")
	}

	prov := &fakeProvider{feeRate: 5}
	prov.setUTXOs(userScript, 400_000, 150_000)

	return bridgingFixture{tapKey: tapKey,
		dto: sendtx.BridgingTxDto{
			Network:      common.NetworkRegtest,
			SenderAddr:   userAddr,
			BridgeAddr:   bridgeAddr,
			DstChainID:   4,
			Receiver:     cardanoReceiver(57),
			Amount:       100_000,
			BridgingFee:  1_000,
			OperationFee: 300,

			SenderRedeemScript: redeemer,
		},
		prov:       prov,
		userScript: userScript,
		bridge:     bridgeScript,
	}
}

func TestCreateBridgingTx(t *testing.T) {
	t.Parallel()

	f := newBridgingFixture(t, "p2wpkh")

	res, err := sendtx.CreateBridgingTx(context.Background(), f.prov, f.dto)
	require.NoError(t, err)

	tx := res.Packet.UnsignedTx
	require.EqualValues(t, 2, tx.Version)
	require.Zero(t, tx.LockTime)

	// Outputs: bridge (V), SKY note, change.
	require.Len(t, tx.TxOut, 3)
	require.Equal(t, f.bridge, tx.TxOut[sendtx.BridgeOutputIndex].PkScript)
	require.EqualValues(t, 100_000+1_000+300, tx.TxOut[sendtx.BridgeOutputIndex].Value)
	require.Zero(t, tx.TxOut[sendtx.NoteOutputIndex].Value)
	require.Equal(t, f.userScript, tx.TxOut[2].PkScript)
	require.Equal(t, 2, res.ChangeIndex)

	// One input of 400,000 is enough; it pays V, the Bitcoin fee and the change.
	require.Len(t, tx.TxIn, 1)
	require.Equal(t, f.prov.utxos[0].OutPoint, tx.TxIn[0].PreviousOutPoint)
	require.EqualValues(t, wire.MaxTxInSequenceNum-2, tx.TxIn[0].Sequence, "signals replaceability")

	// 10.5 + 68 + 31 + 31 + (8+1+2+... note) -> checked through the fee
	require.EqualValues(t, 5, res.FeeRate)
	require.Equal(t, int64(res.VSize)*5, res.Fee)
	require.EqualValues(t, 400_000, tx.TxOut[0].Value+tx.TxOut[2].Value+res.Fee)

	amount, err := res.Packet.GetTxFee()
	require.NoError(t, err)
	require.EqualValues(t, res.Fee, amount)

	// The wallet gets the UTXO data it needs to show the amounts and to sign.
	require.NotNil(t, res.Packet.Inputs[0].WitnessUtxo)
	require.EqualValues(t, 400_000, res.Packet.Inputs[0].WitnessUtxo.Value)
	require.Equal(t, f.userScript, res.Packet.Inputs[0].WitnessUtxo.PkScript)
	require.NotNil(t, res.Packet.Inputs[0].NonWitnessUtxo, "P2WPKH signers need the previous transaction too")

	// The oracle's parser accepts the transaction and reads back what was asked for.
	dep, err := sendtx.ParseDeposit(tx, [][]byte{f.bridge}, f.userScript)
	require.NoError(t, err)
	require.Equal(t, sendtx.TypeBridge, dep.Note.Type)
	require.EqualValues(t, 4, dep.Note.DestChainID)
	require.Equal(t, f.dto.Receiver, dep.Note.Receiver)
	require.EqualValues(t, 1_000, dep.Note.BridgingFee)
	require.EqualValues(t, 300, dep.Note.OperationFee)
	require.EqualValues(t, 100_000, dep.BridgedAmount)
	require.Equal(t, f.userScript, dep.RefundScript)
	require.Equal(t, sendtx.BridgeOutputIndex, dep.BridgeOutput)
	require.Equal(t, sendtx.NoteOutputIndex, dep.NoteOutput)

	// The PSBT survives serialization.
	b64, err := res.Base64()
	require.NoError(t, err)

	back, err := psbt.NewFromRawBytes(bytes.NewReader([]byte(b64)), true)
	require.NoError(t, err)
	require.Equal(t, tx.TxHash(), back.UnsignedTx.TxHash())
	require.Equal(t, f.userScript, back.Inputs[0].WitnessUtxo.PkScript)
}

func TestCreateBridgingTxEstimatesFeeRate(t *testing.T) {
	t.Parallel()

	f := newBridgingFixture(t, "p2wpkh")
	f.prov.feeRate = 12.5

	res, err := sendtx.CreateBridgingTx(context.Background(), f.prov, f.dto)
	require.NoError(t, err)
	require.Equal(t, sendtx.DefaultConfTarget, f.prov.confTarget)
	require.EqualValues(t, 12.5, res.FeeRate)

	f.dto.ConfTarget = 2
	_, err = sendtx.CreateBridgingTx(context.Background(), f.prov, f.dto)
	require.NoError(t, err)
	require.Equal(t, 2, f.prov.confTarget)

	// An explicit rate skips the estimate.
	f.prov.confTarget = 0
	f.dto.FeeRate = 3
	res, err = sendtx.CreateBridgingTx(context.Background(), f.prov, f.dto)
	require.NoError(t, err)
	require.Zero(t, f.prov.confTarget)
	require.EqualValues(t, 3, res.FeeRate)

	// An estimate below the floor is raised to it.
	f.dto.FeeRate = 0
	f.prov.feeRate = 0.2
	res, err = sendtx.CreateBridgingTx(context.Background(), f.prov, f.dto)
	require.NoError(t, err)
	require.EqualValues(t, 1, res.FeeRate)
}

func TestCreateBridgingTxProviderErrors(t *testing.T) {
	t.Parallel()

	f := newBridgingFixture(t, "p2wpkh")
	f.prov.feeErr = provider.ErrNoFeeEstimate

	_, err := sendtx.CreateBridgingTx(context.Background(), f.prov, f.dto)
	require.ErrorIs(t, err, provider.ErrNoFeeEstimate)

	f.prov.feeErr = nil
	f.prov.utxosErr = errors.New("backend down")

	_, err = sendtx.CreateBridgingTx(context.Background(), f.prov, f.dto)
	require.ErrorContains(t, err, "backend down")
	require.Equal(t, f.dto.SenderAddr, f.prov.utxoAddr)
}

func TestCreateBridgingTxInsufficientAndUnconfirmed(t *testing.T) {
	t.Parallel()

	f := newBridgingFixture(t, "p2wpkh")
	f.prov.setUTXOs(f.userScript, 100_000)

	_, err := sendtx.CreateBridgingTx(context.Background(), f.prov, f.dto)
	require.ErrorContains(t, err, "insufficient funds")

	// Needs two inputs.
	f.prov.setUTXOs(f.userScript, 60_000, 60_000)
	res, err := sendtx.CreateBridgingTx(context.Background(), f.prov, f.dto)
	require.NoError(t, err)
	require.Len(t, res.Packet.UnsignedTx.TxIn, 2)

	// An unconfirmed output is not spent unless asked.
	f.prov.setUTXOs(f.userScript, 500_000)
	f.prov.utxos[0].Confirmed = false

	_, err = sendtx.CreateBridgingTx(context.Background(), f.prov, f.dto)
	require.ErrorContains(t, err, "insufficient funds")

	f.dto.AllowUnconfirmed = true
	_, err = sendtx.CreateBridgingTx(context.Background(), f.prov, f.dto)
	require.NoError(t, err)
}

func TestCreateBridgingTxDustChange(t *testing.T) {
	t.Parallel()

	f := newBridgingFixture(t, "p2wpkh")
	f.dto.FeeRate = 1

	// V = 101,300. The no-change size is 10.5 + 68 + 43 + 31 + (8+1+75+... ) so look at the plan
	// from the other side: give just a little more than V plus the fee and expect no change.
	probe, err := sendtx.CreateBridgingTx(context.Background(), f.prov, f.dto)
	require.NoError(t, err)

	noChange := probe.Packet.UnsignedTx.TxOut
	changeSize := 8 + 1 + len(f.userScript)
	feeNoChange := probe.Fee - int64(changeSize) // 1 sat/vB, the change output is 31 vB

	f.prov.setUTXOs(f.userScript, 101_300+feeNoChange+100)
	res, err := sendtx.CreateBridgingTx(context.Background(), f.prov, f.dto)
	require.NoError(t, err)
	require.Equal(t, -1, res.ChangeIndex)
	require.Len(t, res.Packet.UnsignedTx.TxOut, 2)
	require.EqualValues(t, feeNoChange+100, res.Fee, "dust change goes to the fee")
	require.Len(t, noChange, 3)
}

func TestCreateBridgingTxRejects(t *testing.T) {
	t.Parallel()

	tests := map[string]func(d *sendtx.BridgingTxDto){
		"zero amount":           func(d *sendtx.BridgingTxDto) { d.Amount = 0 },
		"amount over int64":     func(d *sendtx.BridgingTxDto) { d.Amount = math.MaxInt64 + 1 },
		"amount + fees wraps":   func(d *sendtx.BridgingTxDto) { d.Amount = math.MaxInt64 - 5 },
		"bridging fee cap":      func(d *sendtx.BridgingTxDto) { d.BridgingFee = sendtx.MaxFee + 1 },
		"operation fee cap":     func(d *sendtx.BridgingTxDto) { d.OperationFee = sendtx.MaxFee + 1 },
		"bad receiver":          func(d *sendtx.BridgingTxDto) { d.Receiver = sendtx.Receiver{Encoding: sendtx.EncodingEVM} },
		"empty sender":          func(d *sendtx.BridgingTxDto) { d.SenderAddr = "" },
		"garbage sender":        func(d *sendtx.BridgingTxDto) { d.SenderAddr = "not-an-address" },
		"empty bridge":          func(d *sendtx.BridgingTxDto) { d.BridgeAddr = "" },
		"mainnet bridge":        func(d *sendtx.BridgingTxDto) { d.BridgeAddr = "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4" },
		"unknown network":       func(d *sendtx.BridgingTxDto) { d.Network = "dogecoin" },
		"negative fee rate":     func(d *sendtx.BridgingTxDto) { d.FeeRate = -1 },
		"taproot key on wpkh":   func(d *sendtx.BridgingTxDto) { d.SenderTaprootKey = make([]byte, 32) },
		"fee rate above max":    func(d *sendtx.BridgingTxDto) { d.FeeRate = 10_001 },
		"fee rate 1e17":         func(d *sendtx.BridgingTxDto) { d.FeeRate = 1e17 },
		"fee rate over own max": func(d *sendtx.BridgingTxDto) { d.FeeRate = 11; d.MaxFeeRate = 10 },
		"short taproot key":     func(d *sendtx.BridgingTxDto) { d.SenderTaprootKey = make([]byte, 31) },
		"dust amount to p2tr":   func(d *sendtx.BridgingTxDto) { d.Amount = 1; d.BridgingFee = 0; d.OperationFee = 0 },
		"V below bridge dust":   func(d *sendtx.BridgingTxDto) { d.Amount = 100; d.BridgingFee = 100; d.OperationFee = 0 },
		"not a bridge address":  func(d *sendtx.BridgingTxDto) { d.BridgeAddr = "bcrt1qinvalid" },
	}

	for name, edit := range tests {
		f := newBridgingFixture(t, "p2wpkh")
		edit(&f.dto)

		res, err := sendtx.CreateBridgingTx(context.Background(), f.prov, f.dto)
		require.Error(t, err, name)
		require.Nil(t, res, name)
	}
}

func TestCreateFundTx(t *testing.T) {
	t.Parallel()

	f := newBridgingFixture(t, "p2wpkh")
	f.dto.Receiver = evmReceiver()
	f.dto.BridgingFee, f.dto.OperationFee = 0, 0

	res, err := sendtx.CreateFundTx(context.Background(), f.prov, f.dto)
	require.NoError(t, err)

	dep, err := sendtx.ParseDeposit(res.Packet.UnsignedTx, [][]byte{f.bridge}, f.userScript)
	require.NoError(t, err)
	require.Equal(t, sendtx.TypeFund, dep.Note.Type)
	require.EqualValues(t, f.dto.Amount, dep.BridgedAmount)
}

func TestCreateBridgingTxTaproot(t *testing.T) {
	t.Parallel()

	f := newBridgingFixture(t, "p2tr")
	f.dto.SenderTaprootKey = f.tapKey

	res, err := sendtx.CreateBridgingTx(context.Background(), f.prov, f.dto)
	require.NoError(t, err)
	require.Equal(t, f.tapKey, res.Packet.Inputs[0].TaprootInternalKey)
	require.True(t, txscript.IsPayToTaproot(res.Packet.Inputs[0].WitnessUtxo.PkScript))
	require.Nil(t, res.Packet.Inputs[0].NonWitnessUtxo, "Taproot inputs commit to every amount")
}

func TestCreateBridgingTxTaprootKeyMustMatchAddress(t *testing.T) {
	t.Parallel()

	f := newBridgingFixture(t, "p2tr")

	_, _, other := taprootPair(t, "somebody-else")
	for name, key := range map[string][]byte{
		"another key":  other,
		"random bytes": seed("tap-internal"),
		"not on curve": bytes.Repeat([]byte{0xff}, 32),
		"too short":    f.tapKey[:31],
	} {
		f.dto.SenderTaprootKey = key

		res, err := sendtx.CreateBridgingTx(context.Background(), f.prov, f.dto)
		require.Error(t, err, name)
		require.Nil(t, res, name)
	}

	f.dto.SenderTaprootKey = other
	_, err := sendtx.CreateBridgingTx(context.Background(), f.prov, f.dto)
	require.ErrorContains(t, err, "does not match the sender address")
}

// checkPrevTxFailures runs the checks every sender with a full previous transaction shares.
func checkPrevTxFailures(t *testing.T, f bridgingFixture, kind string) {
	t.Helper()

	run := func() error {
		_, err := sendtx.CreateBridgingTx(context.Background(), f.prov, f.dto)

		return err
	}

	prevHash := f.prov.utxos[0].OutPoint.Hash
	good := f.prov.txs[prevHash]

	// The provider does not have the transaction.
	f.prov.txs = nil

	require.ErrorIs(t, run(), provider.ErrNotFound, kind)

	// The provider returns another transaction than asked for.
	other := wire.NewMsgTx(2)
	other.AddTxOut(wire.NewTxOut(400_000, f.userScript))
	f.prov.txs = map[chainhash.Hash]*wire.MsgTx{prevHash: other}

	require.ErrorContains(t, run(), "different transaction", kind)

	f.prov.txs = map[chainhash.Hash]*wire.MsgTx{prevHash: good}

	// The listed value differs from the previous transaction (an inflated UTXO would hide a fee).
	listed := f.prov.utxos[0].Value
	f.prov.utxos[0].Value = listed + 1

	require.ErrorContains(t, run(), "does not match", kind)

	f.prov.utxos[0].Value = listed - 1

	require.ErrorContains(t, run(), "does not match", kind)

	f.prov.utxos[0].Value = listed

	// The output index does not exist.
	index := f.prov.utxos[0].OutPoint.Index
	f.prov.utxos[0].OutPoint.Index = 5

	require.ErrorContains(t, run(), "no output", kind)

	f.prov.utxos[0].OutPoint.Index = index

	// The previous transaction pays another script.
	wrong := wire.NewMsgTx(2)
	wrong.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: 7}, nil, nil))
	wrong.AddTxOut(wire.NewTxOut(listed, f.bridge))
	f.prov.utxos[0].OutPoint.Hash = wrong.TxHash()
	f.prov.txs = map[chainhash.Hash]*wire.MsgTx{wrong.TxHash(): wrong}

	require.ErrorContains(t, run(), "does not match", kind)
}

// TestCreateBridgingTxFullPreviousTx: every sender but Taproot gets the whole previous
// transaction in the PSBT, bound to the UTXO the provider listed.
func TestCreateBridgingTxFullPreviousTx(t *testing.T) {
	t.Parallel()

	for _, kind := range []string{"p2wpkh", "p2pkh", "p2sh"} {
		f := newBridgingFixture(t, kind)

		res, err := sendtx.CreateBridgingTx(context.Background(), f.prov, f.dto)
		require.NoError(t, err, kind)

		in := res.Packet.Inputs[0]
		require.NotNil(t, in.NonWitnessUtxo, kind)
		require.Equal(t, f.prov.utxos[0].OutPoint.Hash, in.NonWitnessUtxo.TxHash(), kind)

		if kind == "p2pkh" {
			require.Nil(t, in.WitnessUtxo, kind)
		} else {
			require.NotNil(t, in.WitnessUtxo, kind)
			require.EqualValues(t, 400_000, in.WitnessUtxo.Value, kind)
		}

		if kind == "p2sh" {
			require.Equal(t, f.dto.SenderRedeemScript, in.RedeemScript)
		} else {
			require.Nil(t, in.RedeemScript, kind)
		}

		checkPrevTxFailures(t, f, kind)
	}
}

func TestCreateBridgingTxP2SHRedeemScript(t *testing.T) {
	t.Parallel()

	f := newBridgingFixture(t, "p2sh")
	good := f.dto.SenderRedeemScript

	// A P2WSH-looking redeem script whose hash is the address's: another nested type.
	p2wsh := append([]byte{txscript.OP_0, 32}, seed("wsh")...)

	tests := map[string][]byte{
		"missing":          nil,
		"another script":   append([]byte{txscript.OP_0, 20}, seed("other")[:20]...),
		"not p2wpkh":       p2wsh,
		"truncated":        good[:21],
		"trailing byte":    append(bytes.Clone(good), txscript.OP_NOP),
		"empty non-nil":    {},
		"p2tr-like script": append([]byte{txscript.OP_1, 32}, seed("tr")...),
	}

	for name, redeem := range tests {
		f.dto.SenderRedeemScript = redeem

		res, err := sendtx.CreateBridgingTx(context.Background(), f.prov, f.dto)
		require.Error(t, err, name)
		require.Nil(t, res, name)
	}

	f.dto.SenderRedeemScript = nil
	_, err := sendtx.CreateBridgingTx(context.Background(), f.prov, f.dto)
	require.ErrorContains(t, err, "needs its redeem script")

	f.dto.SenderRedeemScript = tests["another script"]
	_, err = sendtx.CreateBridgingTx(context.Background(), f.prov, f.dto)
	require.ErrorContains(t, err, "does not match the P2SH address")

	// A P2SH sender whose redeem script hashes right but is not P2WPKH.
	addr, err := address.NewAddressScriptHash(p2wsh, regtestParams)
	require.NoError(t, err)

	f.dto.SenderAddr, f.dto.SenderRedeemScript = addr.EncodeAddress(), p2wsh
	_, err = sendtx.CreateBridgingTx(context.Background(), f.prov, f.dto)
	require.ErrorContains(t, err, "only P2SH-P2WPKH")

	// A redeem script for a sender that is not P2SH.
	w := newBridgingFixture(t, "p2wpkh")
	w.dto.SenderRedeemScript = good
	_, err = sendtx.CreateBridgingTx(context.Background(), w.prov, w.dto)
	require.ErrorContains(t, err, "only for a P2SH sender")
}

func TestCreateSendTx(t *testing.T) {
	t.Parallel()

	f := newBridgingFixture(t, "p2wpkh")
	toAddr, toScript := testAddr(t, "p2wpkh", "payee")
	toAddr2, toScript2 := testAddr(t, "p2tr", "payee2")

	res, err := sendtx.CreateSendTx(context.Background(), f.prov, sendtx.SendTxDto{
		Network:    common.NetworkRegtest,
		SenderAddr: f.dto.SenderAddr,
		Receivers:  []sendtx.SendReceiver{{Addr: toAddr, Amount: 10_000}, {Addr: toAddr2, Amount: 20_000}},
		Data:       []byte("hello"),
		FeeRate:    2,
	})
	require.NoError(t, err)

	outs := res.Packet.UnsignedTx.TxOut
	require.Len(t, outs, 4)
	require.Equal(t, toScript, outs[0].PkScript)
	require.EqualValues(t, 10_000, outs[0].Value)
	require.Equal(t, toScript2, outs[1].PkScript)
	require.Equal(t, append([]byte{txscript.OP_RETURN, 5}, "hello"...), outs[2].PkScript)
	require.Equal(t, f.userScript, outs[3].PkScript)
	require.Equal(t, 3, res.ChangeIndex)
	require.EqualValues(t, int64(res.VSize)*2, res.Fee)

	// Without data and with one receiver.
	res, err = sendtx.CreateSendTx(context.Background(), f.prov, sendtx.SendTxDto{
		Network:    common.NetworkRegtest,
		SenderAddr: f.dto.SenderAddr,
		Receivers:  []sendtx.SendReceiver{{Addr: toAddr, Amount: 10_000}},
	})
	require.NoError(t, err)
	require.Len(t, res.Packet.UnsignedTx.TxOut, 2)
}

func TestCreateSendTxRejects(t *testing.T) {
	t.Parallel()

	f := newBridgingFixture(t, "p2wpkh")
	toAddr, _ := testAddr(t, "p2wpkh", "payee")
	good := func() sendtx.SendTxDto {
		return sendtx.SendTxDto{
			Network: common.NetworkRegtest, SenderAddr: f.dto.SenderAddr,
			Receivers: []sendtx.SendReceiver{{Addr: toAddr, Amount: 10_000}}, FeeRate: 1,
		}
	}

	tests := map[string]func(d *sendtx.SendTxDto){
		"no receivers":    func(d *sendtx.SendTxDto) { d.Receivers = nil },
		"zero amount":     func(d *sendtx.SendTxDto) { d.Receivers[0].Amount = 0 },
		"amount too big":  func(d *sendtx.SendTxDto) { d.Receivers[0].Amount = math.MaxInt64 + 1 },
		"bad receiver":    func(d *sendtx.SendTxDto) { d.Receivers[0].Addr = "nope" },
		"bad sender":      func(d *sendtx.SendTxDto) { d.SenderAddr = "nope" },
		"data too long":   func(d *sendtx.SendTxDto) { d.Data = make([]byte, sendtx.MaxNoteSize+1) },
		"dust receiver":   func(d *sendtx.SendTxDto) { d.Receivers[0].Amount = 100 },
		"too much to pay": func(d *sendtx.SendTxDto) { d.Receivers[0].Amount = 10_000_000 },
	}

	for name, edit := range tests {
		d := good()
		edit(&d)

		res, err := sendtx.CreateSendTx(context.Background(), f.prov, d)
		require.Error(t, err, name)
		require.Nil(t, res, name)
	}

	// Data of 80 bytes and of one byte (an OP_N-range byte) are encoded minimally.
	for _, data := range [][]byte{make([]byte, sendtx.MaxNoteSize), {0x05}} {
		d := good()
		d.Data = data

		res, err := sendtx.CreateSendTx(context.Background(), f.prov, d)
		require.NoError(t, err)

		script := res.Packet.UnsignedTx.TxOut[1].PkScript

		var pushes [][]byte

		tok := txscript.MakeScriptTokenizer(0, script[1:])
		for tok.Next() {
			pushes = append(pushes, tok.Data())
		}

		require.NoError(t, tok.Err())
		require.Len(t, pushes, 1)
	}
}

// TestCreateBridgingTxHostileFeeEstimate: a provider that answers with an absurd, NaN or
// infinite estimate must not make the transaction pay it.
func TestCreateBridgingTxHostileFeeEstimate(t *testing.T) {
	t.Parallel()

	for _, rate := range []provider.FeeRate{1e17, 1e300, 10_001, provider.FeeRate(math.Inf(1)), provider.FeeRate(math.NaN()), -5} {
		f := newBridgingFixture(t, "p2wpkh")
		f.prov.feeRate = rate

		res, err := sendtx.CreateBridgingTx(context.Background(), f.prov, f.dto)
		require.Error(t, err, "rate %v", rate)
		require.Nil(t, res, "rate %v", rate)
	}

	// 10,000 is the default maximum and fine; a caller can raise or lower the limit.
	f := newBridgingFixture(t, "p2wpkh")
	f.prov.feeRate = 10_000
	f.prov.setUTXOs(f.userScript, 100_000_000)

	res, err := sendtx.CreateBridgingTx(context.Background(), f.prov, f.dto)
	require.NoError(t, err)
	require.EqualValues(t, 10_000, res.FeeRate)

	f.dto.MaxFeeRate = 100
	_, err = sendtx.CreateBridgingTx(context.Background(), f.prov, f.dto)
	require.ErrorIs(t, err, txbuilder.ErrFeeRateTooHigh)
}

// The maximum bounds the rate the transaction uses, after the txbuilder.MinFeeRate floor.
func TestCreateTxMaxFeeRateAppliesAfterTheFloor(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	// A given rate below the floor, with a maximum below the floor: refused on every path.
	f := newBridgingFixture(t, "p2wpkh")
	f.dto.FeeRate, f.dto.MaxFeeRate = 0.2, 0.5

	_, err := sendtx.CreateBridgingTx(ctx, f.prov, f.dto)
	require.ErrorIs(t, err, txbuilder.ErrFeeRateTooHigh)
	require.ErrorContains(t, err, "raised to the minimum")

	_, err = sendtx.CreateFundTx(ctx, f.prov, f.dto)
	require.ErrorIs(t, err, txbuilder.ErrFeeRateTooHigh)

	toAddr, _ := testAddr(t, "p2wpkh", "payee")
	_, err = sendtx.CreateSendTx(ctx, f.prov, sendtx.SendTxDto{
		Network:    common.NetworkRegtest,
		SenderAddr: f.dto.SenderAddr,
		Receivers:  []sendtx.SendReceiver{{Addr: toAddr, Amount: 10_000}},
		FeeRate:    0.2,
		MaxFeeRate: 0.5,
	})
	require.ErrorIs(t, err, txbuilder.ErrFeeRateTooHigh)

	// An estimate below the floor, with the default maximum: the floor is used and reported.
	f = newBridgingFixture(t, "p2wpkh")
	f.prov.feeRate = 0.2

	res, err := sendtx.CreateBridgingTx(ctx, f.prov, f.dto)
	require.NoError(t, err)
	require.Equal(t, txbuilder.MinFeeRate, res.FeeRate)
	require.GreaterOrEqual(t, res.Fee, int64(res.VSize))

	// The same estimate with a maximum below the floor is refused.
	f.dto.MaxFeeRate = 0.5
	_, err = sendtx.CreateBridgingTx(ctx, f.prov, f.dto)
	require.ErrorIs(t, err, txbuilder.ErrFeeRateTooHigh)
}

func TestCreateSendTxRejectsSkyMagicInData(t *testing.T) {
	t.Parallel()

	f := newBridgingFixture(t, "p2wpkh")
	toAddr, _ := testAddr(t, "p2wpkh", "payee")

	for _, data := range [][]byte{[]byte("SKY"), []byte("SKY\x01\x01"), []byte("hello SKY world")} {
		_, err := sendtx.CreateSendTx(context.Background(), f.prov, sendtx.SendTxDto{
			Network: common.NetworkRegtest, SenderAddr: f.dto.SenderAddr,
			Receivers: []sendtx.SendReceiver{{Addr: toAddr, Amount: 10_000}}, Data: data, FeeRate: 1,
		})
		require.ErrorContains(t, err, "SKY magic", string(data))
	}
}
