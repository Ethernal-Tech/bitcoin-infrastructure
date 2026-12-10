package provider_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/common"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
)

// testHeader builds the JSON of a block header that is consistent: the hash is the hash of the
// header made from the other fields.
func testHeader(t *testing.T, height int64, prev, merkle chainhash.Hash, confirmations int64) (chainhash.Hash, map[string]any) {
	t.Helper()

	const bits = uint32(0x1d00ffff)

	blockTime := 1_700_000_000 + height
	header := wire.BlockHeader{
		Version: 0x20000000, PrevBlock: prev, MerkleRoot: merkle, Timestamp: time.Unix(blockTime, 0), Bits: bits, Nonce: 42,
	}
	hash := header.BlockHash()

	out := map[string]any{
		"hash": hash.String(), "height": height, "confirmations": confirmations, "time": blockTime,
		"mediantime": blockTime - 600, "version": 0x20000000, "merkleroot": merkle.String(),
		"nonce": 42, "bits": fmt.Sprintf("%08x", bits), "nTx": 1,
	}

	if prev != (chainhash.Hash{}) {
		out["previousblockhash"] = prev.String()
	}

	return hash, out
}

func pairMerkle(a, b chainhash.Hash) chainhash.Hash {
	return chainhash.DoubleHashH(append(append([]byte{}, a[:]...), b[:]...))
}

// testBlock is a block of a coinbase and a spend with the node's JSON for it.
type testBlock struct {
	hash     chainhash.Hash
	coinbase *wire.MsgTx
	spend    *wire.MsgTx
	json     map[string]any
}

func newTestBlock(t *testing.T, prevout any) testBlock {
	t.Helper()

	spend := sampleTx(t, 3, 9)
	coinbase := coinbaseWithCommitment(spend)
	prev := hashOf(t, strings.Repeat("0b", 32))

	hash, blockJSON := testHeader(t, 840_000, prev, pairMerkle(coinbase.TxHash(), spend.TxHash()), 1)
	blockJSON["nTx"] = 2
	blockJSON["tx"] = []any{
		map[string]any{
			"txid": coinbase.TxHash().String(), "hex": serialize(t, coinbase),
			"vin": []any{map[string]any{"coinbase": "0102", "sequence": 0}},
		},
		map[string]any{
			"txid": spend.TxHash().String(), "hex": serialize(t, spend), "fee": json.RawMessage("0.00002345"),
			"vin": []any{map[string]any{"txid": "aa", "vout": 9, "prevout": prevout}},
		},
	}

	return testBlock{hash: hash, coinbase: coinbase, spend: spend, json: blockJSON}
}

// coinbaseWithCommitment is a coinbase with the BIP141 witness commitment to the transactions txs
// (that follow it in the block) and an all-zero reserved value.
func coinbaseWithCommitment(txs ...*wire.MsgTx) *wire.MsgTx {
	wtxids := make([]chainhash.Hash, 1, 1+len(txs))
	for _, tx := range txs {
		wtxids = append(wtxids, tx.WitnessHash())
	}

	level := wtxids
	for len(level) > 1 {
		var next []chainhash.Hash

		for i := 0; i < len(level); i += 2 {
			right := level[min(i+1, len(level)-1)]
			next = append(next, pairMerkle(level[i], right))
		}

		level = next
	}

	reserved := make([]byte, 32)
	commitment := chainhash.DoubleHashH(append(append([]byte{}, level[0][:]...), reserved...))

	coinbase := wire.NewMsgTx(2)
	in := wire.NewTxIn(wire.NewOutPoint(&chainhash.Hash{}, wire.MaxPrevOutIndex), []byte{1, 2}, wire.TxWitness{reserved})
	coinbase.AddTxIn(in)
	coinbase.AddTxOut(wire.NewTxOut(5_000_000_000, []byte{0x51}))
	coinbase.AddTxOut(wire.NewTxOut(0, append([]byte{0x6a, 0x24, 0xaa, 0x21, 0xa9, 0xed}, commitment[:]...)))

	return coinbase
}

func goodPrevout(script []byte) map[string]any {
	return map[string]any{
		"height": 800_000, "value": json.RawMessage("0.00012345"),
		"scriptPubKey": map[string]any{"hex": hex.EncodeToString(script)},
	}
}

func goodPrevoutValue(btc string) map[string]any {
	return map[string]any{
		"height": 800_000, "value": json.RawMessage(btc),
		"scriptPubKey": map[string]any{"hex": "5120010203"},
	}
}

func TestBitcoindGetBlockWithPrevouts(t *testing.T) {
	t.Parallel()

	prevoutScript := []byte{0x51, 0x20, 1, 2, 3}

	t.Run("verbosity 3 block", func(t *testing.T) {
		t.Parallel()

		blk := newTestBlock(t, goodPrevout(prevoutScript))
		node := newMockNode(t, func(call rpcCall, _ int) rpcReply {
			require.Equal(t, "getblock", call.Method)
			require.JSONEq(t, `"`+blk.hash.String()+`"`, string(call.Params[0]))
			require.JSONEq(t, `3`, string(call.Params[1]))

			return result(blk.json)
		})

		block, err := newTestBitcoind(t, node.URL).GetBlock(context.Background(), blk.hash)
		require.NoError(t, err)

		require.Equal(t, blk.hash, block.Hash)
		require.EqualValues(t, 840_000, block.Height)
		require.Equal(t, hashOf(t, strings.Repeat("0b", 32)), *block.PrevHash)
		require.Nil(t, block.NextHash)
		require.EqualValues(t, 2, block.TxCount)
		require.Len(t, block.Txs, 2)

		require.True(t, block.Txs[0].Coinbase)
		require.Nil(t, block.Txs[0].Prevouts)
		require.Equal(t, blk.coinbase.TxHash(), block.Txs[0].Txid)
		require.Zero(t, block.Txs[0].Fee)

		tx := block.Txs[1]
		require.False(t, tx.Coinbase)
		require.Equal(t, blk.spend.TxHash(), tx.Txid)
		require.Equal(t, blk.spend.TxHash(), tx.Tx.TxHash())
		require.EqualValues(t, 2_345, tx.Fee)
		require.Len(t, tx.Prevouts, 1)
		require.EqualValues(t, 12_345, tx.Prevouts[0].Value)
		require.Equal(t, prevoutScript, tx.Prevouts[0].PkScript)
	})

	t.Run("missing prevouts fail closed", func(t *testing.T) {
		t.Parallel()

		blk := newTestBlock(t, nil)
		node := newMockNode(t, func(rpcCall, int) rpcReply { return result(blk.json) })

		block, err := newTestBitcoind(t, node.URL).GetBlock(context.Background(), blk.hash)
		require.ErrorIs(t, err, provider.ErrPrevoutsUnavailable)
		require.Nil(t, block)
		require.Equal(t, 1, node.count(""))
	})

	t.Run("unknown block", func(t *testing.T) {
		t.Parallel()

		node := newMockNode(t, func(rpcCall, int) rpcReply { return rpcErr(-5, "Block not found") })
		client := newTestBitcoind(t, node.URL)
		hash := hashOf(t, strings.Repeat("0a", 32))

		_, err := client.GetBlock(context.Background(), hash)
		require.ErrorIs(t, err, provider.ErrNotFound)

		_, err = client.GetBlockHeader(context.Background(), hash)
		require.ErrorIs(t, err, provider.ErrNotFound)
	})
}

// TestBitcoindGetBlockRejectsTamperedAnswers: an endpoint that lies about a block is caught.
func TestBitcoindGetBlockRejectsTamperedAnswers(t *testing.T) {
	t.Parallel()

	script := []byte{0x51, 0x20, 1, 2, 3}

	for name, tc := range map[string]struct {
		tamper func(_ *testing.T, blk testBlock) (answer map[string]any, ask chainhash.Hash)
		want   error
	}{
		"block not on the best chain": {
			func(_ *testing.T, blk testBlock) (map[string]any, chainhash.Hash) {
				blk.json["confirmations"] = -1

				return blk.json, blk.hash
			}, provider.ErrNotOnBestChain,
		},
		"answer for another block": {
			func(_ *testing.T, blk testBlock) (map[string]any, chainhash.Hash) {
				return blk.json, hashOf(t, strings.Repeat("0f", 32))
			}, provider.ErrInvalidResponse,
		},
		"header field changed": {
			func(_ *testing.T, blk testBlock) (map[string]any, chainhash.Hash) {
				blk.json["nonce"] = 43

				return blk.json, blk.hash
			}, provider.ErrInvalidResponse,
		},
		"bits changed": {
			func(_ *testing.T, blk testBlock) (map[string]any, chainhash.Hash) {
				blk.json["bits"] = "1d00fffe"

				return blk.json, blk.hash
			}, provider.ErrInvalidResponse,
		},
		"bad bits": {
			func(_ *testing.T, blk testBlock) (map[string]any, chainhash.Hash) {
				blk.json["bits"] = "zz"

				return blk.json, blk.hash
			}, provider.ErrInvalidResponse,
		},
		"nTx does not match": {
			func(_ *testing.T, blk testBlock) (map[string]any, chainhash.Hash) {
				blk.json["nTx"] = 3

				return blk.json, blk.hash
			}, provider.ErrInvalidResponse,
		},
		"transaction dropped": {
			func(_ *testing.T, blk testBlock) (map[string]any, chainhash.Hash) {
				blk.json["tx"] = blk.json["tx"].([]any)[:1]
				blk.json["nTx"] = 1

				return blk.json, blk.hash
			}, provider.ErrInvalidResponse,
		},
		"transactions swapped for others": {
			// a valid header, with the Merkle root of other transactions than it carries
			func(_ *testing.T, blk testBlock) (map[string]any, chainhash.Hash) {
				other := sampleTx(t, 2, 77)
				hash, header := testHeader(t, 840_000, hashOf(t, strings.Repeat("0b", 32)),
					pairMerkle(blk.coinbase.TxHash(), other.TxHash()), 1)
				header["nTx"] = 2
				header["tx"] = blk.json["tx"]

				return header, hash
			}, provider.ErrInvalidResponse,
		},
		"tampered witness data": {
			// the spend's witness is changed; the txid (and so the Merkle root) stays
			func(t *testing.T, blk testBlock) (map[string]any, chainhash.Hash) {
				t.Helper()

				tampered := blk.spend.Copy()
				tampered.TxIn[0].Witness = wire.TxWitness{{0xde, 0xad}}
				require.Equal(t, blk.spend.TxHash(), tampered.TxHash())

				blk.json["tx"].([]any)[1].(map[string]any)["hex"] = serialize(t, tampered)

				return blk.json, blk.hash
			}, provider.ErrInvalidWitnessCommitment,
		},
		"witness data without a commitment": {
			func(t *testing.T, blk testBlock) (map[string]any, chainhash.Hash) {
				t.Helper()

				bare := wire.NewMsgTx(2)
				bare.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&chainhash.Hash{}, wire.MaxPrevOutIndex), []byte{1, 2}, nil))
				bare.AddTxOut(wire.NewTxOut(5_000_000_000, []byte{0x51}))

				hash, header := testHeader(t, 840_000, hashOf(t, strings.Repeat("0b", 32)),
					pairMerkle(bare.TxHash(), blk.spend.TxHash()), 1)
				header["nTx"] = 2
				header["tx"] = blk.json["tx"]
				header["tx"].([]any)[0].(map[string]any)["txid"] = bare.TxHash().String()
				header["tx"].([]any)[0].(map[string]any)["hex"] = serialize(t, bare)

				return header, hash
			}, provider.ErrInvalidWitnessCommitment,
		},
		"commitment without a reserved value": {
			func(t *testing.T, blk testBlock) (map[string]any, chainhash.Hash) {
				t.Helper()

				noReserved := blk.coinbase.Copy()
				noReserved.TxIn[0].Witness = nil
				blk.json["tx"].([]any)[0].(map[string]any)["hex"] = serialize(t, noReserved)

				return blk.json, blk.hash
			}, provider.ErrInvalidWitnessCommitment,
		},
		"fee that is not prevouts minus outputs": {
			func(_ *testing.T, blk testBlock) (map[string]any, chainhash.Hash) {
				blk.json["tx"].([]any)[1].(map[string]any)["fee"] = json.RawMessage("0.00009999")

				return blk.json, blk.hash
			}, provider.ErrInvalidResponse,
		},
		"outputs above the prevouts": {
			func(_ *testing.T, blk testBlock) (map[string]any, chainhash.Hash) {
				blk.json["tx"].([]any)[1].(map[string]any)["vin"].([]any)[0].(map[string]any)["prevout"] = goodPrevoutValue("0.00000001")

				return blk.json, blk.hash
			}, provider.ErrInvalidResponse,
		},
		"txid that does not match the hex": {
			func(_ *testing.T, blk testBlock) (map[string]any, chainhash.Hash) {
				blk.json["tx"].([]any)[1].(map[string]any)["txid"] = strings.Repeat("00", 32)

				return blk.json, blk.hash
			}, provider.ErrInvalidResponse,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			blk := newTestBlock(t, goodPrevout(script))
			answer, ask := tc.tamper(t, blk)
			node := newMockNode(t, func(rpcCall, int) rpcReply { return result(answer) })

			block, err := newTestBitcoind(t, node.URL).GetBlock(context.Background(), ask)
			require.ErrorIs(t, err, tc.want)
			require.Nil(t, block)
		})
	}
}

func TestBitcoindGetBlockHeaderRejectsTamperedAnswers(t *testing.T) {
	t.Parallel()

	hash, header := testHeader(t, 10, hashOf(t, strings.Repeat("0b", 32)), hashOf(t, strings.Repeat("0c", 32)), 1)
	node := newMockNode(t, func(rpcCall, int) rpcReply { return result(header) })
	client := newTestBitcoind(t, node.URL)

	got, err := client.GetBlockHeader(context.Background(), hash)
	require.NoError(t, err)
	require.Equal(t, hash, got.Hash)

	header["merkleroot"] = strings.Repeat("0d", 32)

	_, err = client.GetBlockHeader(context.Background(), hash)
	require.ErrorIs(t, err, provider.ErrInvalidResponse)
}

func TestBitcoindHeaderAndHashes(t *testing.T) {
	t.Parallel()

	prev := hashOf(t, strings.Repeat("0b", 32))
	hashA, header := testHeader(t, 7, prev, hashOf(t, strings.Repeat("0c", 32)), 1)

	node := newMockNode(t, func(call rpcCall, _ int) rpcReply {
		switch call.Method {
		case "getblockhash":
			if string(call.Params[0]) == "99999999" {
				return rpcErr(-8, "Block height out of range")
			}

			return result(hashA.String())
		case "getbestblockhash":
			return result(hashA.String())
		case "getblockheader":
			require.JSONEq(t, "true", string(call.Params[1]))

			return result(header)
		default:
			t.Errorf("unexpected method %s", call.Method)

			return rpcErr(-32601, "no")
		}
	})
	client := newTestBitcoind(t, node.URL)
	ctx := context.Background()

	hash, err := client.GetBlockHash(ctx, 7)
	require.NoError(t, err)
	require.Equal(t, hashA, hash)

	_, err = client.GetBlockHash(ctx, 99_999_999)
	require.ErrorIs(t, err, provider.ErrNotFound)

	got, err := client.GetBlockHeader(ctx, hash)
	require.NoError(t, err)
	require.EqualValues(t, 7, got.Height)
	require.Equal(t, prev, *got.PrevHash)
	require.EqualValues(t, 1_700_000_007-600, got.MedianTime)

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
	blockHash, header := testHeader(t, 321, hashOf(t, strings.Repeat("0b", 32)), hashOf(t, strings.Repeat("0c", 32)), 5)
	_, staleHeader := testHeader(t, 321, hashOf(t, strings.Repeat("0b", 32)), hashOf(t, strings.Repeat("0c", 32)), -1)

	// state decides what the node knows: "mempool", "chain", "stale" (in a block that left the
	// best chain), "unknown", "noindex" (no -txindex), "wrongtx" (answers with another tx).
	newNode := func(t *testing.T, state string) *mockNode {
		t.Helper()

		return newMockNode(t, func(call rpcCall, n int) rpcReply {
			switch call.Method {
			case "getmempoolentry":
				// the stale transaction is not in the mempool at first and has returned by the second look
				if state == "mempool" || (state == "stale-remempool" && n > 2) {
					return result(map[string]any{"vsize": 100, "fees": map[string]any{"base": json.RawMessage("0.00001")}})
				}

				return rpcErr(-5, "Transaction not in mempool")
			case "getrawtransaction":
				switch state {
				case "unknown":
					return rpcErr(-5, "No such mempool or blockchain transaction. Use gettransaction for wallet transactions.")
				case "noindex":
					return rpcErr(-5, "No such mempool transaction. Use -txindex or provide a block hash to enable "+
						"blockchain transaction queries. Use gettransaction for wallet transactions.")
				case "wrongtx":
					if string(call.Params[1]) == "false" {
						return result(serialize(t, sampleTx(t, 2, 6)))
					}

					return result(map[string]any{"txid": strings.Repeat("00", 32), "blockhash": blockHash.String()})
				}

				if string(call.Params[1]) == "false" {
					return result(serialize(t, tx))
				}

				return result(map[string]any{"txid": txid.String(), "blockhash": blockHash.String(), "blocktime": 1_700_000_123})
			case "getblockheader":
				if strings.HasPrefix(state, "stale") {
					return result(staleHeader)
				}

				return result(header)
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
			State: provider.TxStateConfirmed, BlockHeight: 321, BlockHash: blockHash, BlockTime: 1_700_000_123,
		}, status)
	})

	t.Run("block left the best chain: not confirmed, not in the mempool", func(t *testing.T) {
		t.Parallel()

		status, err := newTestBitcoind(t, newNode(t, "stale").URL).GetTxStatus(context.Background(), txid)
		require.NoError(t, err)
		require.Equal(t, provider.TxStatus{State: provider.TxStateNotFound}, status)
	})

	t.Run("block left the best chain: back in the mempool", func(t *testing.T) {
		t.Parallel()

		status, err := newTestBitcoind(t, newNode(t, "stale-remempool").URL).GetTxStatus(context.Background(), txid)
		require.NoError(t, err)
		require.Equal(t, provider.TxStatus{State: provider.TxStateMempool}, status)
	})

	t.Run("unknown", func(t *testing.T) {
		t.Parallel()

		client := newTestBitcoind(t, newNode(t, "unknown").URL)

		status, err := client.GetTxStatus(context.Background(), txid)
		require.NoError(t, err)
		require.Equal(t, provider.TxStateNotFound, status.State)

		_, err = client.GetTx(context.Background(), txid)
		require.ErrorIs(t, err, provider.ErrNotFound)
		require.NotErrorIs(t, err, provider.ErrTxIndexRequired)
	})

	t.Run("node without txindex", func(t *testing.T) {
		t.Parallel()

		client := newTestBitcoind(t, newNode(t, "noindex").URL)

		_, err := client.GetTxStatus(context.Background(), txid)
		require.ErrorIs(t, err, provider.ErrTxIndexRequired)
		require.NotErrorIs(t, err, provider.ErrNotFound)

		_, err = client.GetTx(context.Background(), txid)
		require.ErrorIs(t, err, provider.ErrTxIndexRequired)
		require.NotErrorIs(t, err, provider.ErrNotFound)
	})

	t.Run("GetTx", func(t *testing.T) {
		t.Parallel()

		got, err := newTestBitcoind(t, newNode(t, "chain").URL).GetTx(context.Background(), txid)
		require.NoError(t, err)
		require.Equal(t, txid, got.TxHash())
	})

	t.Run("another transaction than asked for", func(t *testing.T) {
		t.Parallel()

		client := newTestBitcoind(t, newNode(t, "wrongtx").URL)

		got, err := client.GetTx(context.Background(), txid)
		require.ErrorIs(t, err, provider.ErrInvalidResponse)
		require.Nil(t, got)

		_, err = client.GetTxStatus(context.Background(), txid)
		require.ErrorIs(t, err, provider.ErrInvalidResponse)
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

// Real mainnet headers: the header of a block hashes to its id, so a header answer is accepted
// exactly when its fields are the real ones. The values are the published ones and each hash
// below is recomputed from the fields by the code under test, which is the check.
func TestBitcoindGetBlockHeaderMainnetVectors(t *testing.T) {
	t.Parallel()

	for name, v := range map[string]struct {
		hash, prev, merkle, bits string
		version                  int32
		time                     int64
		nonce                    uint32
	}{
		"genesis": {
			"000000000019d6689c085ae165831e934ff763ae46a2a6c172b3f1b60a8ce26f", "",
			"4a5e1e4baab89f3a32518a88c31bc87f618f76673e2cc77ab2127b7afdeda33b", "1d00ffff", 1, 1231006505, 2083236893,
		},
		"block 170": {
			"00000000d1145790a8694403d4063f323d499e655c83426834d4ce2f8dd4a2ee",
			"000000002a22cfee1f2c846adbd12b3e183d4f97683f85dad08a79780a84bd55",
			"7dac2c5666815c17a3b36427de37bb9d2e2c5ccec3f8633eb91a4205cb4c10ff", "1d00ffff", 1, 1231731025, 1889418792,
		},
		"block 100000": {
			"000000000003ba27aa200b1cecaad478d2b00432346c3f1f3986da1afd33e506",
			"000000000002d01c1fccc21636b607dfd930d31d01c3a62104612a1719011250",
			"f3e94742aca4b5ef85488dc37c06c3282295ffec960994b2c0d5ac2a25a95766", "1b04864c", 1, 1293623863, 274148111,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			header := map[string]any{
				"hash": v.hash, "height": 1, "confirmations": 1, "time": v.time, "mediantime": v.time,
				"version": v.version, "merkleroot": v.merkle, "nonce": v.nonce, "bits": v.bits, "nTx": 1,
			}
			if v.prev != "" {
				header["previousblockhash"] = v.prev
			}

			node := newMockNode(t, func(rpcCall, int) rpcReply { return result(header) })
			client := newTestBitcoind(t, node.URL)

			got, err := client.GetBlockHeader(context.Background(), hashOf(t, v.hash))
			require.NoError(t, err)
			require.Equal(t, hashOf(t, v.hash), got.Hash)

			// one field off and the header is another block's
			header["nonce"] = v.nonce + 1

			_, err = client.GetBlockHeader(context.Background(), hashOf(t, v.hash))
			require.ErrorIs(t, err, provider.ErrInvalidResponse)
		})
	}
}

// A block in which no transaction has witness data needs no commitment.
func TestBitcoindGetBlockWithoutWitnessDataNeedsNoCommitment(t *testing.T) {
	t.Parallel()

	blk := newTestBlock(t, goodPrevout([]byte{0x51, 0x20, 1, 2, 3}))

	bare := wire.NewMsgTx(2)
	bare.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&chainhash.Hash{}, wire.MaxPrevOutIndex), []byte{1, 2}, nil))
	bare.AddTxOut(wire.NewTxOut(5_000_000_000, []byte{0x51}))

	spend := blk.spend.Copy()
	for _, in := range spend.TxIn {
		in.Witness = nil
	}

	hash, header := testHeader(t, 840_000, hashOf(t, strings.Repeat("0b", 32)),
		pairMerkle(bare.TxHash(), spend.TxHash()), 1)
	header["nTx"] = 2
	header["tx"] = blk.json["tx"]
	header["tx"].([]any)[0].(map[string]any)["txid"] = bare.TxHash().String()
	header["tx"].([]any)[0].(map[string]any)["hex"] = serialize(t, bare)
	header["tx"].([]any)[1].(map[string]any)["txid"] = spend.TxHash().String()
	header["tx"].([]any)[1].(map[string]any)["hex"] = serialize(t, spend)

	node := newMockNode(t, func(rpcCall, int) rpcReply { return result(header) })

	_, err := newTestBitcoind(t, node.URL).GetBlock(context.Background(), hash)
	require.NoError(t, err)
}

// Before SegWit activated on mainnet an output that starts like a witness commitment is ordinary
// data; from the activation height the same block is refused (the commitment is wrong).
func TestBitcoindGetBlockWitnessCommitmentIsEnforcedFromSegwitActivation(t *testing.T) {
	t.Parallel()

	blk := newTestBlock(t, goodPrevout([]byte{0x51, 0x20, 1, 2, 3}))

	lookalike := wire.NewMsgTx(2)
	lookalike.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&chainhash.Hash{}, wire.MaxPrevOutIndex), []byte{1, 2}, nil))
	lookalike.AddTxOut(wire.NewTxOut(5_000_000_000, []byte{0x51}))
	lookalike.AddTxOut(wire.NewTxOut(0, append([]byte{0x6a, 0x24, 0xaa, 0x21, 0xa9, 0xed}, make([]byte, 32)...)))

	spend := blk.spend.Copy()
	for _, in := range spend.TxIn {
		in.Witness = nil
	}

	for height, wantErr := range map[int64]bool{400_000: false, 481_823: false, 481_824: true, 840_000: true} {
		hash, header := testHeader(t, height, hashOf(t, strings.Repeat("0b", 32)),
			pairMerkle(lookalike.TxHash(), spend.TxHash()), 1)
		header["nTx"] = 2
		header["tx"] = []any{
			map[string]any{"txid": lookalike.TxHash().String(), "hex": serialize(t, lookalike)},
			blk.json["tx"].([]any)[1],
		}
		header["tx"].([]any)[1] = map[string]any{
			"txid": spend.TxHash().String(), "hex": serialize(t, spend), "fee": json.RawMessage("0.00002345"),
			"vin": blk.json["tx"].([]any)[1].(map[string]any)["vin"],
		}

		node := newMockNode(t, func(rpcCall, int) rpcReply { return result(header) })

		client, err := provider.NewBitcoindClient(provider.BitcoindConfig{
			URL: node.URL, Retry: fastRetry, Network: common.NetworkMainnet,
		})
		require.NoError(t, err)

		// The caller's own height decides.
		_, err = client.GetBlockAtHeight(context.Background(), hash, height)
		if wantErr {
			require.ErrorIs(t, err, provider.ErrInvalidWitnessCommitment, "height %d", height)
		} else {
			require.NoError(t, err, "height %d", height)
		}

		// Without a height the commitment is never skipped, on any network.
		_, err = client.GetBlock(context.Background(), hash)
		require.ErrorIs(t, err, provider.ErrInvalidWitnessCommitment, "plain GetBlock at reported height %d", height)

		// A hostile node reports a pre-activation height for a block the caller knows is later:
		// refused as a height mismatch, the commitment is not skipped on the node's say-so.
		if height >= 481_824 {
			low := header["height"]
			header["height"] = 400_000
			_, err = client.GetBlockAtHeight(context.Background(), hash, height)
			require.ErrorIs(t, err, provider.ErrInvalidResponse, "height %d", height)

			header["height"] = low
		}

		// A node that reports another height than the caller's is refused on any height.
		_, err = client.GetBlockAtHeight(context.Background(), hash, height+1)
		require.ErrorIs(t, err, provider.ErrInvalidResponse, "mismatch at %d", height)
	}
}

// The network is required and must be a supported one: an empty or unknown value would apply the
// wrong SegWit activation rule to mainnet blocks.
func TestBitcoindConfigRequiresASupportedNetwork(t *testing.T) {
	t.Parallel()

	for _, network := range []common.Network{"", "testnet3", "MAINNET", "dogenet"} {
		_, err := provider.NewBitcoindClient(provider.BitcoindConfig{URL: "http://127.0.0.1:8332", Network: network})
		require.ErrorIs(t, err, provider.ErrInvalidConfig, "network %q", network)
	}

	for _, network := range common.SupportedNetworks() {
		_, err := provider.NewBitcoindClient(provider.BitcoindConfig{URL: "http://127.0.0.1:8332", Network: network})
		require.NoError(t, err, "network %q", network)
	}
}

// Before SegWit activation a block has no witness data: a provider that attaches witness stacks
// (the txid and the Merkle root do not cover them) to change the weights is refused, while a
// commitment-looking output without witness data stays ordinary data.
func TestBitcoindGetBlockAtHeightRefusesWitnessDataBeforeActivation(t *testing.T) {
	t.Parallel()

	blk := newTestBlock(t, goodPrevout([]byte{0x51, 0x20, 1, 2, 3}))

	lookalike := wire.NewMsgTx(2)
	lookalike.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&chainhash.Hash{}, wire.MaxPrevOutIndex), []byte{1, 2}, nil))
	lookalike.AddTxOut(wire.NewTxOut(5_000_000_000, []byte{0x51}))
	lookalike.AddTxOut(wire.NewTxOut(0, append([]byte{0x6a, 0x24, 0xaa, 0x21, 0xa9, 0xed}, make([]byte, 32)...)))

	for name, withWitness := range map[string]bool{"no witness": false, "injected witness": true} {
		spend := blk.spend.Copy()
		if !withWitness {
			for _, in := range spend.TxIn {
				in.Witness = nil
			}
		} else {
			require.NotEmpty(t, spend.TxIn[0].Witness, "the fixture carries witness data")
		}

		hash, header := testHeader(t, 400_000, hashOf(t, strings.Repeat("0b", 32)),
			pairMerkle(lookalike.TxHash(), spend.TxHash()), 1)
		header["nTx"] = 2
		header["tx"] = []any{
			map[string]any{"txid": lookalike.TxHash().String(), "hex": serialize(t, lookalike)},
			map[string]any{
				"txid": spend.TxHash().String(), "hex": serialize(t, spend), "fee": json.RawMessage("0.00002345"),
				"vin": blk.json["tx"].([]any)[1].(map[string]any)["vin"],
			},
		}

		node := newMockNode(t, func(rpcCall, int) rpcReply { return result(header) })

		client, err := provider.NewBitcoindClient(provider.BitcoindConfig{
			URL: node.URL, Retry: fastRetry, Network: common.NetworkMainnet,
		})
		require.NoError(t, err)

		_, err = client.GetBlockAtHeight(context.Background(), hash, 400_000)
		if withWitness {
			require.ErrorIs(t, err, provider.ErrInvalidWitnessCommitment, name)
		} else {
			require.NoError(t, err, name)
		}
	}
}
