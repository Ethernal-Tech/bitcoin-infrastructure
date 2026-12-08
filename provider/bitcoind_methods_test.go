package provider_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
)

func TestBitcoindGetBlockWithPrevouts(t *testing.T) {
	t.Parallel()

	coinbase := wire.NewMsgTx(2)
	coinbase.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&chainhash.Hash{}, wire.MaxPrevOutIndex), []byte{1, 2}, nil))
	coinbase.AddTxOut(wire.NewTxOut(5_000_000_000, []byte{0x51}))

	spend := sampleTx(t, 3, 9)
	prevoutScript := []byte{0x51, 0x20, 1, 2, 3}

	blockHash := strings.Repeat("0a", 32)
	prevHash := strings.Repeat("0b", 32)

	blockJSON := func(prevout any) map[string]any {
		return map[string]any{
			"hash": blockHash, "height": 840_000, "confirmations": 1, "time": 1_700_000_000, "mediantime": 1_699_999_000,
			"nTx": 2, "previousblockhash": prevHash,
			"tx": []any{
				map[string]any{
					"txid": coinbase.TxHash().String(), "hex": serialize(t, coinbase),
					"vin": []any{map[string]any{"coinbase": "0102", "sequence": 0}},
				},
				map[string]any{
					"txid": spend.TxHash().String(), "hex": serialize(t, spend), "fee": json.RawMessage("0.00001234"),
					"vin": []any{map[string]any{"txid": "aa", "vout": 9, "prevout": prevout}},
				},
			},
		}
	}

	good := map[string]any{
		"height": 800_000, "value": json.RawMessage("0.00012345"),
		"scriptPubKey": map[string]any{"hex": hex.EncodeToString(prevoutScript)},
	}

	t.Run("verbosity 3 block", func(t *testing.T) {
		t.Parallel()

		node := newMockNode(t, func(call rpcCall, _ int) rpcReply {
			require.Equal(t, "getblock", call.Method)
			require.JSONEq(t, `"`+blockHash+`"`, string(call.Params[0]))
			require.JSONEq(t, `3`, string(call.Params[1]))

			return result(blockJSON(good))
		})

		block, err := newTestBitcoind(t, node.URL).GetBlock(context.Background(), hashOf(t, blockHash))
		require.NoError(t, err)

		require.Equal(t, hashOf(t, blockHash), block.Hash)
		require.EqualValues(t, 840_000, block.Height)
		require.Equal(t, hashOf(t, prevHash), *block.PrevHash)
		require.Nil(t, block.NextHash)
		require.EqualValues(t, 2, block.TxCount)
		require.Len(t, block.Txs, 2)

		require.True(t, block.Txs[0].IsCoinbase())
		require.Equal(t, coinbase.TxHash(), block.Txs[0].Txid)
		require.Zero(t, block.Txs[0].Fee)

		tx := block.Txs[1]
		require.False(t, tx.IsCoinbase())
		require.Equal(t, spend.TxHash(), tx.Txid)
		require.Equal(t, spend.TxHash(), tx.Tx.TxHash())
		require.EqualValues(t, 1_234, tx.Fee)
		require.Len(t, tx.Prevouts, 1)
		require.EqualValues(t, 12_345, tx.Prevouts[0].Value)
		require.Equal(t, prevoutScript, tx.Prevouts[0].PkScript)
	})

	t.Run("missing prevouts fail closed", func(t *testing.T) {
		t.Parallel()

		node := newMockNode(t, func(rpcCall, int) rpcReply { return result(blockJSON(nil)) })

		block, err := newTestBitcoind(t, node.URL).GetBlock(context.Background(), hashOf(t, blockHash))
		require.ErrorIs(t, err, provider.ErrPrevoutsUnavailable)
		require.Nil(t, block)
		require.Equal(t, 1, node.count(""))
	})

	t.Run("txid that does not match the hex", func(t *testing.T) {
		t.Parallel()

		node := newMockNode(t, func(rpcCall, int) rpcReply {
			b := blockJSON(good)
			b["tx"].([]any)[1].(map[string]any)["txid"] = strings.Repeat("00", 32)

			return result(b)
		})

		_, err := newTestBitcoind(t, node.URL).GetBlock(context.Background(), hashOf(t, blockHash))
		require.ErrorContains(t, err, "does not match")
	})

	t.Run("unknown block", func(t *testing.T) {
		t.Parallel()

		node := newMockNode(t, func(rpcCall, int) rpcReply { return rpcErr(-5, "Block not found") })
		client := newTestBitcoind(t, node.URL)

		_, err := client.GetBlock(context.Background(), hashOf(t, blockHash))
		require.ErrorIs(t, err, provider.ErrNotFound)

		_, err = client.GetBlockHeader(context.Background(), hashOf(t, blockHash))
		require.ErrorIs(t, err, provider.ErrNotFound)
	})
}

func TestBitcoindHeaderAndHashes(t *testing.T) {
	t.Parallel()

	hashA, hashB := strings.Repeat("0a", 32), strings.Repeat("0b", 32)

	node := newMockNode(t, func(call rpcCall, _ int) rpcReply {
		switch call.Method {
		case "getblockhash":
			if string(call.Params[0]) == "99999999" {
				return rpcErr(-8, "Block height out of range")
			}

			return result(hashA)
		case "getbestblockhash":
			return result(hashA)
		case "getblockheader":
			require.JSONEq(t, "true", string(call.Params[1]))

			return result(map[string]any{
				"hash": hashA, "height": 7, "confirmations": 1, "time": 10, "mediantime": 9, "nTx": 3,
				"previousblockhash": hashB,
			})
		default:
			t.Errorf("unexpected method %s", call.Method)

			return rpcErr(-32601, "no")
		}
	})
	client := newTestBitcoind(t, node.URL)
	ctx := context.Background()

	hash, err := client.GetBlockHash(ctx, 7)
	require.NoError(t, err)
	require.Equal(t, hashOf(t, hashA), hash)

	_, err = client.GetBlockHash(ctx, 99_999_999)
	require.ErrorIs(t, err, provider.ErrNotFound)

	header, err := client.GetBlockHeader(ctx, hash)
	require.NoError(t, err)
	require.EqualValues(t, 7, header.Height)
	require.Equal(t, hashOf(t, hashB), *header.PrevHash)
	require.EqualValues(t, 9, header.MedianTime)

	// GetTip: the height comes from the header of the best hash.
	tip, err := client.GetTip(ctx)
	require.NoError(t, err)
	require.Equal(t, provider.Tip{Height: 7, Hash: hash}, tip)
}

func TestBitcoindMempool(t *testing.T) {
	t.Parallel()

	txid, parent, child := strings.Repeat("01", 32), strings.Repeat("02", 32), strings.Repeat("03", 32)

	node := newMockNode(t, func(call rpcCall, _ int) rpcReply {
		switch call.Method {
		case "getmempoolentry":
			if string(call.Params[0]) != `"`+txid+`"` {
				return rpcErr(-5, "Transaction not in mempool")
			}

			return result(map[string]any{
				"vsize": 150, "weight": 600, "time": 1700, "height": 100,
				"ancestorcount": 2, "ancestorsize": 300, "descendantcount": 1, "descendantsize": 150,
				"fees": map[string]any{
					"base": json.RawMessage("0.00001500"), "modified": json.RawMessage("0.00001600"),
					"ancestor": json.RawMessage("0.00003000"), "descendant": json.RawMessage("0.00001500"),
				},
				"depends": []string{parent}, "spentby": []string{child},
			})
		case "getrawmempool":
			require.Empty(t, call.Params)

			return result([]string{txid, parent})
		default:
			return rpcErr(-32601, "no")
		}
	})
	client := newTestBitcoind(t, node.URL)
	ctx := context.Background()

	entry, err := client.GetMempoolEntry(ctx, hashOf(t, txid))
	require.NoError(t, err)
	require.Equal(t, &provider.MempoolEntry{
		VSize: 150, Weight: 600, Time: 1700, Height: 100,
		BaseFee: 1500, ModifiedFee: 1600, AncestorFee: 3000, DescendantFee: 1500,
		AncestorCount: 2, AncestorSize: 300, DescendantCount: 1, DescendantSize: 150,
		Depends: []chainhash.Hash{hashOf(t, parent)}, SpentBy: []chainhash.Hash{hashOf(t, child)},
	}, entry)

	_, err = client.GetMempoolEntry(ctx, hashOf(t, parent))
	require.ErrorIs(t, err, provider.ErrNotFound)

	all, err := client.GetRawMempool(ctx)
	require.NoError(t, err)
	require.Equal(t, []chainhash.Hash{hashOf(t, txid), hashOf(t, parent)}, all)
}

func TestBitcoindTestMempoolAccept(t *testing.T) {
	t.Parallel()

	first, second := sampleTx(t, 3, 1), sampleTx(t, 2, 2)

	node := newMockNode(t, func(call rpcCall, _ int) rpcReply {
		require.Equal(t, "testmempoolaccept", call.Method)

		var raws []string
		require.NoError(t, json.Unmarshal(call.Params[0], &raws))
		require.Equal(t, []string{serialize(t, first), serialize(t, second)}, raws)

		return result([]any{
			map[string]any{
				"txid": first.TxHash().String(), "wtxid": first.WitnessHash().String(), "allowed": true, "vsize": 120,
				"fees": map[string]any{
					"base": json.RawMessage("0.00000500"), "effective-feerate": json.RawMessage("0.00004166"),
				},
			},
			map[string]any{
				"txid": second.TxHash().String(), "allowed": false, "reject-reason": "bad-txns-inputs-missingorspent",
			},
		})
	})

	results, err := newTestBitcoind(t, node.URL).TestMempoolAccept(context.Background(), first, second)
	require.NoError(t, err)
	require.Len(t, results, 2)

	require.True(t, results[0].Allowed)
	require.NoError(t, results[0].Err())
	require.EqualValues(t, 120, results[0].VSize)
	require.EqualValues(t, 500, results[0].Fee)
	require.InDelta(t, 4.166, float64(results[0].EffectiveFeeRate), 1e-9)
	require.Equal(t, first.WitnessHash(), results[0].Wtxid)

	require.False(t, results[1].Allowed)
	require.ErrorIs(t, results[1].Err(), provider.ErrRejected)
	require.ErrorIs(t, results[1].Err(), provider.ErrMissingInputs)

	_, err = newTestBitcoind(t, node.URL).TestMempoolAccept(context.Background())
	require.Error(t, err)
}

func TestBitcoindSubmitPackage(t *testing.T) {
	t.Parallel()

	parent, child := sampleTx(t, 3, 1), sampleTx(t, 3, 2)

	reply := func(msg string, childError string) map[string]any {
		childResult := map[string]any{"txid": child.TxHash().String(), "vsize": 150}
		if childError != "" {
			childResult["error"] = childError
		} else {
			childResult["fees"] = map[string]any{
				"base": json.RawMessage("0.00005000"), "effective-feerate": json.RawMessage("0.00016667"),
			}
		}

		return map[string]any{
			"package_msg": msg,
			// keyed by wtxid, child first: the client puts them back in submission order
			"tx-results": map[string]any{
				child.WitnessHash().String(): childResult,
				parent.WitnessHash().String(): map[string]any{
					"txid": parent.TxHash().String(), "vsize": 110,
					"fees": map[string]any{"base": json.RawMessage("0"), "effective-feerate": json.RawMessage("0.00016667")},
				},
			},
			"replaced-transactions": []string{},
		}
	}

	t.Run("success", func(t *testing.T) {
		t.Parallel()

		node := newMockNode(t, func(call rpcCall, _ int) rpcReply {
			require.Equal(t, "submitpackage", call.Method)
			require.JSONEq(t, `["`+serialize(t, parent)+`","`+serialize(t, child)+`"]`, string(call.Params[0]))

			return result(reply("success", ""))
		})

		res, err := newTestBitcoind(t, node.URL).SubmitPackage(context.Background(), []*wire.MsgTx{parent, child})
		require.NoError(t, err)
		require.Equal(t, "success", res.Message)
		require.Len(t, res.Txs, 2)
		require.Equal(t, parent.TxHash(), res.Txs[0].Txid)
		require.EqualValues(t, 110, res.Txs[0].VSize)
		require.Zero(t, res.Txs[0].Fee)
		require.Equal(t, child.TxHash(), res.Txs[1].Txid)
		require.EqualValues(t, 5_000, res.Txs[1].Fee)
		require.InDelta(t, 16.667, float64(res.Txs[1].EffectiveFeeRate), 1e-9)
	})

	t.Run("rejected", func(t *testing.T) {
		t.Parallel()

		node := newMockNode(t, func(rpcCall, int) rpcReply {
			return result(reply("transaction failure", "TRUC-violation, tx has an unconfirmed ancestor"))
		})

		res, err := newTestBitcoind(t, node.URL).SubmitPackage(context.Background(), []*wire.MsgTx{parent, child})
		require.ErrorIs(t, err, provider.ErrPackageRejected)
		require.ErrorIs(t, err, provider.ErrRejected)
		require.Contains(t, err.Error(), "TRUC-violation")
		require.NotNil(t, res)
		require.Equal(t, "transaction failure", res.Message)
		require.Contains(t, res.Txs[1].Error, "TRUC-violation")
		require.Empty(t, res.Txs[0].Error)
	})

	t.Run("already known child is typed", func(t *testing.T) {
		t.Parallel()

		node := newMockNode(t, func(rpcCall, int) rpcReply {
			return result(reply("transaction failure", "txn-already-in-mempool"))
		})

		_, err := newTestBitcoind(t, node.URL).SubmitPackage(context.Background(), []*wire.MsgTx{parent, child})
		require.ErrorIs(t, err, provider.ErrPackageRejected)
		require.ErrorIs(t, err, provider.ErrAlreadyKnown)
	})

	t.Run("provider without submitpackage", func(t *testing.T) {
		t.Parallel()

		node := newMockNode(t, func(rpcCall, int) rpcReply { return rpcErr(-32601, "Method not found") })

		res, err := newTestBitcoind(t, node.URL).SubmitPackage(context.Background(), []*wire.MsgTx{parent, child})
		require.ErrorIs(t, err, provider.ErrMethodNotFound)
		require.Nil(t, res)
		require.Equal(t, 1, node.count(""))
	})
}

func TestBitcoindGetUtxos(t *testing.T) {
	t.Parallel()

	txid := strings.Repeat("0c", 32)
	address := "bcrt1pexampleaddress0"

	node := newMockNode(t, func(call rpcCall, _ int) rpcReply {
		require.Equal(t, "scantxoutset", call.Method)
		require.JSONEq(t, `"start"`, string(call.Params[0]))
		require.JSONEq(t, `["addr(`+address+`)"]`, string(call.Params[1]))

		return result(map[string]any{
			"success": true, "height": 200,
			"unspents": []any{
				map[string]any{"txid": txid, "vout": 1, "amount": json.RawMessage("0.00123456"), "height": 150, "coinbase": false},
				map[string]any{"txid": txid, "vout": 3, "amount": json.RawMessage("50"), "height": 120, "coinbase": true},
			},
		})
	})
	client := newTestBitcoind(t, node.URL)

	utxos, err := client.GetUtxos(context.Background(), address)
	require.NoError(t, err)
	require.Equal(t, []provider.Utxo{
		{OutPoint: *wire.NewOutPoint(ptr(hashOf(t, txid)), 1), Value: 123_456, Confirmed: true, BlockHeight: 150},
		{OutPoint: *wire.NewOutPoint(ptr(hashOf(t, txid)), 3), Value: 5_000_000_000, Confirmed: true, BlockHeight: 120},
	}, utxos)

	// An address that could change the descriptor never reaches the node.
	before := node.count("")

	for _, bad := range []string{"", "x) or addr(y", "bc1q space", "addr(a)#00"} {
		_, err = client.GetUtxos(context.Background(), bad)
		require.Error(t, err, bad)
	}

	require.Equal(t, before, node.count(""))
}

func TestBitcoindGetUtxosScanFailure(t *testing.T) {
	t.Parallel()

	node := newMockNode(t, func(rpcCall, int) rpcReply { return result(map[string]any{"success": false}) })

	_, err := newTestBitcoind(t, node.URL).GetUtxos(context.Background(), "bc1qexample")
	require.Error(t, err)
}

func TestBitcoindGetTxAndStatus(t *testing.T) {
	t.Parallel()

	tx := sampleTx(t, 2, 5)
	txid := tx.TxHash()
	blockHash := strings.Repeat("0d", 32)

	// state decides what the node knows: "mempool", "chain" or "unknown".
	newNode := func(t *testing.T, state string) *mockNode {
		t.Helper()

		return newMockNode(t, func(call rpcCall, _ int) rpcReply {
			switch call.Method {
			case "getmempoolentry":
				if state == "mempool" {
					return result(map[string]any{"vsize": 100, "fees": map[string]any{"base": json.RawMessage("0.00001")}})
				}

				return rpcErr(-5, "Transaction not in mempool")
			case "getrawtransaction":
				if state == "unknown" {
					return rpcErr(-5, "No such mempool or blockchain transaction. Use gettransaction for wallet transactions.")
				}

				if string(call.Params[1]) == "false" {
					return result(serialize(t, tx))
				}

				return result(map[string]any{"txid": txid.String(), "blockhash": blockHash, "blocktime": 1_700_000_123})
			case "getblockheader":
				return result(map[string]any{"hash": blockHash, "height": 321, "confirmations": 5})
			default:
				return rpcErr(-32601, "no")
			}
		})
	}

	t.Run("mempool", func(t *testing.T) {
		t.Parallel()

		node := newNode(t, "mempool")

		status, err := newTestBitcoind(t, node.URL).GetTxStatus(context.Background(), txid)
		require.NoError(t, err)
		require.Equal(t, provider.TxStatus{State: provider.TxStateMempool}, status)
		require.Equal(t, 1, node.count(""), "the mempool answers; no further call")
	})

	t.Run("confirmed", func(t *testing.T) {
		t.Parallel()

		status, err := newTestBitcoind(t, newNode(t, "chain").URL).GetTxStatus(context.Background(), txid)
		require.NoError(t, err)
		require.Equal(t, provider.TxStatus{
			State: provider.TxStateConfirmed, BlockHeight: 321, BlockHash: hashOf(t, blockHash), BlockTime: 1_700_000_123,
		}, status)
	})

	t.Run("unknown", func(t *testing.T) {
		t.Parallel()

		client := newTestBitcoind(t, newNode(t, "unknown").URL)

		status, err := client.GetTxStatus(context.Background(), txid)
		require.NoError(t, err)
		require.Equal(t, provider.TxStateNotFound, status.State)

		_, err = client.GetTx(context.Background(), txid)
		require.ErrorIs(t, err, provider.ErrNotFound)
	})

	t.Run("GetTx", func(t *testing.T) {
		t.Parallel()

		got, err := newTestBitcoind(t, newNode(t, "chain").URL).GetTx(context.Background(), txid)
		require.NoError(t, err)
		require.Equal(t, txid, got.TxHash())
	})

	t.Run("other errors surface", func(t *testing.T) {
		t.Parallel()

		node := newMockNode(t, func(rpcCall, int) rpcReply { return rpcReply{Status: http.StatusUnauthorized, RawBody: "unauthorized"} })

		_, err := newTestBitcoind(t, node.URL).GetTxStatus(context.Background(), txid)
		require.Error(t, err)
	})
}

func ptr[T any](v T) *T {
	return &v
}
