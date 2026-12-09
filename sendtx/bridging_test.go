package sendtx_test

import (
	"bytes"
	"context"
	"errors"
	"math"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/sendtx"
)

type bridgingFixture struct {
	dto        sendtx.BridgingTxDto
	prov       *fakeProvider
	userScript []byte
	bridge     []byte
}

func newBridgingFixture(t *testing.T, kind string) bridgingFixture {
	t.Helper()

	userAddr, userScript := testAddr(t, kind, "user")
	bridgeAddr, bridgeScript := testAddr(t, "p2tr", "bridge")

	prov := &fakeProvider{
		utxos:   []provider.Utxo{confirmed(1, 400_000), confirmed(2, 150_000)},
		feeRate: 5,
	}

	return bridgingFixture{
		dto: sendtx.BridgingTxDto{
			Network:      common.NetworkRegtest,
			SenderAddr:   userAddr,
			BridgeAddr:   bridgeAddr,
			DstChainID:   4,
			Receiver:     cardanoReceiver(57),
			Amount:       100_000,
			BridgingFee:  1_000,
			OperationFee: 300,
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
	require.Nil(t, res.Packet.Inputs[0].NonWitnessUtxo)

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
	f.prov.utxos = []provider.Utxo{confirmed(1, 100_000)}

	_, err := sendtx.CreateBridgingTx(context.Background(), f.prov, f.dto)
	require.ErrorContains(t, err, "insufficient funds")

	// Needs two inputs.
	f.prov.utxos = []provider.Utxo{confirmed(1, 60_000), confirmed(2, 60_000)}
	res, err := sendtx.CreateBridgingTx(context.Background(), f.prov, f.dto)
	require.NoError(t, err)
	require.Len(t, res.Packet.UnsignedTx.TxIn, 2)

	// An unconfirmed output is not spent unless asked.
	unconfirmed := provider.Utxo{OutPoint: outPoint(3, 0), Value: 500_000}
	f.prov.utxos = []provider.Utxo{unconfirmed}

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

	f.prov.utxos = []provider.Utxo{confirmed(9, 101_300+feeNoChange+100)}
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
		"zero amount":          func(d *sendtx.BridgingTxDto) { d.Amount = 0 },
		"amount over int64":    func(d *sendtx.BridgingTxDto) { d.Amount = math.MaxInt64 + 1 },
		"amount + fees wraps":  func(d *sendtx.BridgingTxDto) { d.Amount = math.MaxInt64 - 5 },
		"bridging fee cap":     func(d *sendtx.BridgingTxDto) { d.BridgingFee = sendtx.MaxFee + 1 },
		"operation fee cap":    func(d *sendtx.BridgingTxDto) { d.OperationFee = sendtx.MaxFee + 1 },
		"bad receiver":         func(d *sendtx.BridgingTxDto) { d.Receiver = sendtx.Receiver{Encoding: sendtx.EncodingEVM} },
		"empty sender":         func(d *sendtx.BridgingTxDto) { d.SenderAddr = "" },
		"garbage sender":       func(d *sendtx.BridgingTxDto) { d.SenderAddr = "not-an-address" },
		"empty bridge":         func(d *sendtx.BridgingTxDto) { d.BridgeAddr = "" },
		"mainnet bridge":       func(d *sendtx.BridgingTxDto) { d.BridgeAddr = "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4" },
		"unknown network":      func(d *sendtx.BridgingTxDto) { d.Network = "dogecoin" },
		"negative fee rate":    func(d *sendtx.BridgingTxDto) { d.FeeRate = -1 },
		"taproot key on wpkh":  func(d *sendtx.BridgingTxDto) { d.SenderTaprootKey = make([]byte, 32) },
		"short taproot key":    func(d *sendtx.BridgingTxDto) { d.SenderTaprootKey = make([]byte, 31) },
		"dust amount to p2tr":  func(d *sendtx.BridgingTxDto) { d.Amount = 1; d.BridgingFee = 0; d.OperationFee = 0 },
		"V below bridge dust":  func(d *sendtx.BridgingTxDto) { d.Amount = 100; d.BridgingFee = 100; d.OperationFee = 0 },
		"not a bridge address": func(d *sendtx.BridgingTxDto) { d.BridgeAddr = "bcrt1qinvalid" },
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
	key := seed("tap-internal")
	f.dto.SenderTaprootKey = key

	res, err := sendtx.CreateBridgingTx(context.Background(), f.prov, f.dto)
	require.NoError(t, err)
	require.Equal(t, key, res.Packet.Inputs[0].TaprootInternalKey)
	require.True(t, txscript.IsPayToTaproot(res.Packet.Inputs[0].WitnessUtxo.PkScript))
}

func TestCreateBridgingTxNestedAndLegacyNeedPreviousTx(t *testing.T) {
	t.Parallel()

	for _, kind := range []string{"p2pkh", "p2sh"} {
		f := newBridgingFixture(t, kind)

		prev := wire.NewMsgTx(2)
		prev.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: 7}, nil, nil))
		prev.AddTxOut(wire.NewTxOut(400_000, f.userScript))

		f.prov.utxos = []provider.Utxo{{OutPoint: wire.OutPoint{Hash: prev.TxHash(), Index: 0}, Value: 400_000, Confirmed: true}}
		f.prov.txs = map[chainhash.Hash]*wire.MsgTx{prev.TxHash(): prev}

		res, err := sendtx.CreateBridgingTx(context.Background(), f.prov, f.dto)
		require.NoError(t, err, kind)
		require.Equal(t, prev.TxHash(), res.Packet.Inputs[0].NonWitnessUtxo.TxHash(), kind)
		require.Nil(t, res.Packet.Inputs[0].WitnessUtxo, kind)

		// The provider does not have the transaction.
		f.prov.txs = nil
		_, err = sendtx.CreateBridgingTx(context.Background(), f.prov, f.dto)
		require.ErrorIs(t, err, provider.ErrNotFound, kind)

		// The provider returns another transaction than asked for.
		other := wire.NewMsgTx(2)
		other.AddTxOut(wire.NewTxOut(400_000, f.userScript))
		f.prov.txs = map[chainhash.Hash]*wire.MsgTx{prev.TxHash(): other}
		_, err = sendtx.CreateBridgingTx(context.Background(), f.prov, f.dto)
		require.ErrorContains(t, err, "different transaction", kind)

		// The previous transaction does not match the listed UTXO (wrong value).
		wrong := wire.NewMsgTx(2)
		wrong.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: 7}, nil, nil))
		wrong.AddTxOut(wire.NewTxOut(399_999, f.userScript))
		f.prov.utxos = []provider.Utxo{{OutPoint: wire.OutPoint{Hash: wrong.TxHash()}, Value: 400_000, Confirmed: true}}
		f.prov.txs = map[chainhash.Hash]*wire.MsgTx{wrong.TxHash(): wrong}
		_, err = sendtx.CreateBridgingTx(context.Background(), f.prov, f.dto)
		require.ErrorContains(t, err, "does not match", kind)

		// The output index does not exist.
		f.prov.utxos = []provider.Utxo{{OutPoint: wire.OutPoint{Hash: wrong.TxHash(), Index: 5}, Value: 400_000, Confirmed: true}}
		_, err = sendtx.CreateBridgingTx(context.Background(), f.prov, f.dto)
		require.ErrorContains(t, err, "no output", kind)
	}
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
