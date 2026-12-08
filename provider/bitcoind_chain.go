package provider

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// The calls of the indexer: getblockhash, getblock <hash> 3, getblockheader, getbestblockhash.

const blockVerbosityWithPrevouts = 3

// BlockHeader is the part of a block the indexer follows the chain with.
type BlockHeader struct {
	Hash   chainhash.Hash
	Height int64
	// Confirmations is 1 for the tip and -1 when the block is not on the best chain.
	Confirmations int64
	// PrevHash is nil for the genesis block.
	PrevHash *chainhash.Hash
	// NextHash is nil for the tip and for a block that is not on the best chain.
	NextHash *chainhash.Hash
	// Time is the block timestamp and MedianTime the median of the last 11, both Unix seconds.
	Time       int64
	MedianTime int64
	TxCount    int64
}

// BlockTx is a transaction of a block with the outputs its inputs spend.
type BlockTx struct {
	Tx *wire.MsgTx
	// Txid is Tx.TxHash(), as the node reported it.
	Txid chainhash.Hash
	// Fee is the fee in satoshis; 0 for the coinbase.
	Fee int64
	// Prevouts holds the output each input of Tx spends, in input order; nil for the coinbase.
	Prevouts []*wire.TxOut
}

// IsCoinbase reports whether the transaction is the coinbase of its block.
func (t *BlockTx) IsCoinbase() bool {
	return t.Prevouts == nil
}

// Block is a block with all its transactions and their prevouts (getblock verbosity 3).
type Block struct {
	BlockHeader

	Txs []BlockTx
}

type rawHeader struct {
	Hash          string `json:"hash"`
	Height        int64  `json:"height"`
	Confirmations int64  `json:"confirmations"`
	Time          int64  `json:"time"`
	MedianTime    int64  `json:"mediantime"`
	NTx           int64  `json:"nTx"`
	PrevHash      string `json:"previousblockhash"`
	NextHash      string `json:"nextblockhash"`
}

func (r rawHeader) parse() (BlockHeader, error) {
	hash, err := chainhash.NewHashFromStr(r.Hash)
	if err != nil {
		return BlockHeader{}, fmt.Errorf("block hash: %w", err)
	}

	header := BlockHeader{
		Hash:          *hash,
		Height:        r.Height,
		Confirmations: r.Confirmations,
		Time:          r.Time,
		MedianTime:    r.MedianTime,
		TxCount:       r.NTx,
	}

	if r.PrevHash != "" {
		if header.PrevHash, err = chainhash.NewHashFromStr(r.PrevHash); err != nil {
			return BlockHeader{}, fmt.Errorf("previous block hash: %w", err)
		}
	}

	if r.NextHash != "" {
		if header.NextHash, err = chainhash.NewHashFromStr(r.NextHash); err != nil {
			return BlockHeader{}, fmt.Errorf("next block hash: %w", err)
		}
	}

	return header, nil
}

type rawBlock struct {
	rawHeader

	Tx []struct {
		Txid string      `json:"txid"`
		Hex  string      `json:"hex"`
		Fee  json.Number `json:"fee"`
		Vin  []struct {
			Coinbase string `json:"coinbase"`
			Prevout  *struct {
				Value        json.Number `json:"value"`
				ScriptPubKey struct {
					Hex string `json:"hex"`
				} `json:"scriptPubKey"`
			} `json:"prevout"`
		} `json:"vin"`
	} `json:"tx"`
}

// GetBestBlockHash returns the hash of the tip (getbestblockhash).
func (c *BitcoindClient) GetBestBlockHash(ctx context.Context) (chainhash.Hash, error) {
	var hexHash string
	if err := c.call(ctx, "getbestblockhash", &hexHash); err != nil {
		return chainhash.Hash{}, err
	}

	return parseHash("getbestblockhash", hexHash)
}

// GetBlockHash returns the hash of the best-chain block at height (getblockhash). A height
// above the tip is ErrNotFound.
func (c *BitcoindClient) GetBlockHash(ctx context.Context, height int64) (chainhash.Hash, error) {
	var hexHash string
	if err := c.call(ctx, "getblockhash", &hexHash, height); err != nil {
		return chainhash.Hash{}, notFoundOnCode(err, rpcCodeInvalidParameter)
	}

	return parseHash("getblockhash", hexHash)
}

// GetBlockHeader returns the header of the block with the given hash (getblockheader). An
// unknown hash is ErrNotFound.
func (c *BitcoindClient) GetBlockHeader(ctx context.Context, hash chainhash.Hash) (BlockHeader, error) {
	var raw rawHeader
	if err := c.call(ctx, "getblockheader", &raw, hash.String(), true); err != nil {
		return BlockHeader{}, notFoundOnCode(err, rpcCodeInvalidAddressOrKey)
	}

	header, err := raw.parse()
	if err != nil {
		return BlockHeader{}, fmt.Errorf("getblockheader: %w", err)
	}

	return header, nil
}

// GetBlock returns the block with the given hash with the prevouts of every input
// (getblock <hash> 3). An unknown hash is ErrNotFound.
//
// bitcoind leaves the prevouts out when it has no undo data for the block, for instance when
// the block is pruned or not on the best chain. GetBlock then fails with
// ErrPrevoutsUnavailable instead of returning a block the indexer cannot use.
func (c *BitcoindClient) GetBlock(ctx context.Context, hash chainhash.Hash) (*Block, error) {
	var raw rawBlock
	if err := c.call(ctx, "getblock", &raw, hash.String(), blockVerbosityWithPrevouts); err != nil {
		return nil, notFoundOnCode(err, rpcCodeInvalidAddressOrKey)
	}

	header, err := raw.parse()
	if err != nil {
		return nil, fmt.Errorf("getblock: %w", err)
	}

	block := &Block{BlockHeader: header, Txs: make([]BlockTx, 0, len(raw.Tx))}

	for i, rtx := range raw.Tx {
		btx, err := parseBlockTx(rtx.Hex, rtx.Txid, rtx.Fee, i == 0)
		if err != nil {
			return nil, fmt.Errorf("getblock %s: tx %d: %w", hash, i, err)
		}

		if i > 0 {
			if len(rtx.Vin) != len(btx.Tx.TxIn) {
				return nil, fmt.Errorf("getblock %s: tx %d: %d vin entries for %d inputs",
					hash, i, len(rtx.Vin), len(btx.Tx.TxIn))
			}

			btx.Prevouts = make([]*wire.TxOut, len(rtx.Vin))

			for j, vin := range rtx.Vin {
				if vin.Prevout == nil {
					return nil, fmt.Errorf("getblock %s: tx %d input %d: %w", hash, i, j, ErrPrevoutsUnavailable)
				}

				out, err := parseTxOut(vin.Prevout.Value, vin.Prevout.ScriptPubKey.Hex)
				if err != nil {
					return nil, fmt.Errorf("getblock %s: tx %d input %d prevout: %w", hash, i, j, err)
				}

				btx.Prevouts[j] = out
			}
		}

		block.Txs = append(block.Txs, btx)
	}

	return block, nil
}

// parseBlockTx decodes the raw hex of a transaction and checks it against the reported txid.
// The fee is 0 for the coinbase, which has none.
func parseBlockTx(rawHex, txid string, fee json.Number, first bool) (BlockTx, error) {
	tx, err := decodeTx(rawHex)
	if err != nil {
		return BlockTx{}, err
	}

	if got := tx.TxHash().String(); got != txid {
		return BlockTx{}, fmt.Errorf("txid %s does not match the transaction hex (%s)", txid, got)
	}

	btx := BlockTx{Tx: tx, Txid: tx.TxHash()}
	if first {
		// The first transaction of a block is its coinbase: no prevouts, no fee.
		return btx, nil
	}

	if fee != "" {
		if btx.Fee, err = btcToSats(fee); err != nil {
			return BlockTx{}, fmt.Errorf("fee: %w", err)
		}
	}

	return btx, nil
}

func parseTxOut(value json.Number, scriptHex string) (*wire.TxOut, error) {
	sats, err := btcToSats(value)
	if err != nil {
		return nil, err
	}

	script, err := hex.DecodeString(scriptHex)
	if err != nil {
		return nil, fmt.Errorf("script: %w", err)
	}

	return wire.NewTxOut(sats, script), nil
}

func parseHash(method, s string) (chainhash.Hash, error) {
	hash, err := chainhash.NewHashFromStr(s)
	if err != nil {
		return chainhash.Hash{}, fmt.Errorf("%s: %w", method, err)
	}

	return *hash, nil
}

func decodeTx(rawHex string) (*wire.MsgTx, error) {
	raw, err := hex.DecodeString(rawHex)
	if err != nil {
		return nil, fmt.Errorf("transaction hex: %w", err)
	}

	tx := &wire.MsgTx{}
	if err := tx.Deserialize(bytes.NewReader(raw)); err != nil {
		return nil, fmt.Errorf("decode transaction: %w", err)
	}

	return tx, nil
}

func encodeTx(tx *wire.MsgTx) (string, error) {
	var buf bytes.Buffer

	buf.Grow(tx.SerializeSize())

	if err := tx.Serialize(&buf); err != nil {
		return "", fmt.Errorf("encode transaction: %w", err)
	}

	return hex.EncodeToString(buf.Bytes()), nil
}
