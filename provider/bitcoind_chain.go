package provider

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/common"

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

// BlockTx is a transaction of a block with the outputs its inputs spend. GetBlock has checked
// that the transaction hashes to Txid and is part of the block (Merkle root), and that Fee is
// what Prevouts minus the outputs of Tx come to. It cannot check that Prevouts are the outputs
// the inputs really spend (that takes the UTXO set or the funding transactions) or the witness
// data (not committed to by the Merkle root but by the coinbase's witness commitment, which
// GetBlock checks, so the weight is authenticated). The prevout values are the node's word.
type BlockTx struct {
	Tx *wire.MsgTx
	// Txid is Tx.TxHash().
	Txid chainhash.Hash
	// Coinbase is true for the first transaction of the block.
	Coinbase bool
	// Fee is the fee in satoshis; 0 for the coinbase.
	Fee int64
	// Prevouts holds the output each input of Tx spends, in input order; nil for the coinbase.
	Prevouts []*wire.TxOut
}

// Block is a block with all its transactions and their prevouts (getblock verbosity 3).
type Block struct {
	BlockHeader

	Txs []BlockTx
}

type rawHeader struct {
	Version       int32  `json:"version"`
	MerkleRoot    string `json:"merkleroot"`
	Nonce         uint32 `json:"nonce"`
	Bits          string `json:"bits"`
	Hash          string `json:"hash"`
	Height        int64  `json:"height"`
	Confirmations int64  `json:"confirmations"`
	Time          int64  `json:"time"`
	MedianTime    int64  `json:"mediantime"`
	NTx           int64  `json:"nTx"`
	PrevHash      string `json:"previousblockhash"`
	NextHash      string `json:"nextblockhash"`
}

// parse converts the node's header fields and checks that they are the header of the block with
// the requested hash: the answer carries the hash it was asked for and the 80-byte header
// rebuilt from its fields hashes to it, so a lying or confused endpoint cannot hand over another
// block's data.
func (r rawHeader) parse(requested chainhash.Hash) (BlockHeader, chainhash.Hash, error) {
	hash, err := chainhash.NewHashFromStr(r.Hash)
	if err != nil {
		return BlockHeader{}, chainhash.Hash{}, fmt.Errorf("block hash: %w", err)
	}

	if *hash != requested {
		return BlockHeader{}, chainhash.Hash{}, fmt.Errorf(
			"%w: answer is for block %s, not %s", ErrInvalidResponse, hash, requested)
	}

	header := BlockHeader{
		Hash:          *hash,
		Height:        r.Height,
		Confirmations: r.Confirmations,
		Time:          r.Time,
		MedianTime:    r.MedianTime,
		TxCount:       r.NTx,
	}

	var prev chainhash.Hash

	if r.PrevHash != "" {
		if header.PrevHash, err = chainhash.NewHashFromStr(r.PrevHash); err != nil {
			return BlockHeader{}, chainhash.Hash{}, fmt.Errorf("previous block hash: %w", err)
		}

		prev = *header.PrevHash
	}

	if r.NextHash != "" {
		if header.NextHash, err = chainhash.NewHashFromStr(r.NextHash); err != nil {
			return BlockHeader{}, chainhash.Hash{}, fmt.Errorf("next block hash: %w", err)
		}
	}

	merkleRoot, err := chainhash.NewHashFromStr(r.MerkleRoot)
	if err != nil {
		return BlockHeader{}, chainhash.Hash{}, fmt.Errorf("merkle root: %w", err)
	}

	bits, err := strconv.ParseUint(r.Bits, 16, 32)
	if err != nil {
		return BlockHeader{}, chainhash.Hash{}, fmt.Errorf("%w: malformed bits", ErrInvalidResponse)
	}

	if r.Time < 0 || r.Time > math.MaxUint32 {
		return BlockHeader{}, chainhash.Hash{}, fmt.Errorf("%w: block time %d", ErrInvalidResponse, r.Time)
	}

	rebuilt := wire.BlockHeader{
		Version: r.Version, PrevBlock: prev, MerkleRoot: *merkleRoot,
		Timestamp: time.Unix(r.Time, 0), Bits: uint32(bits), Nonce: r.Nonce,
	}

	if got := rebuilt.BlockHash(); got != requested {
		return BlockHeader{}, chainhash.Hash{}, fmt.Errorf(
			"%w: header fields hash to %s, not to block %s", ErrInvalidResponse, got, requested)
	}

	return header, *merkleRoot, nil
}

// merkleRoot computes the Merkle root of the txids of a block. It refuses a list in which two
// transactions of a pair are identical, the shape that lets a different block share a root
// (CVE-2012-2459).
func merkleRoot(txids []chainhash.Hash) (chainhash.Hash, error) {
	if len(txids) == 0 {
		return chainhash.Hash{}, fmt.Errorf("%w: block without transactions", ErrInvalidResponse)
	}

	level := slices.Clone(txids)

	for len(level) > 1 {
		pairs := len(level) / 2
		next := make([]chainhash.Hash, 0, (len(level)+1)/2)

		for i := range pairs {
			left, right := level[2*i], level[2*i+1]
			if left == right {
				return chainhash.Hash{}, fmt.Errorf("%w: duplicate transactions in a Merkle pair", ErrInvalidResponse)
			}

			next = append(next, chainhash.DoubleHashH(append(left[:], right[:]...)))
		}

		if len(level)%2 == 1 {
			last := level[len(level)-1]
			next = append(next, chainhash.DoubleHashH(append(last[:], last[:]...)))
		}

		level = next
	}

	return level[0], nil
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

// GetNodeVersion returns the version number of the node, such as 300100 for 30.1, and its name
// (getnetworkinfo). A hosted provider may not offer the call or may answer with a name of its own.
func (c *BitcoindClient) GetNodeVersion(ctx context.Context) (version int, name string, err error) {
	var raw struct {
		Version    int    `json:"version"`
		Subversion string `json:"subversion"`
	}

	if err := c.call(ctx, "getnetworkinfo", &raw); err != nil {
		return 0, "", err
	}

	if raw.Version <= 0 {
		return 0, "", fmt.Errorf("getnetworkinfo: %w: version %d", ErrInvalidResponse, raw.Version)
	}

	return raw.Version, raw.Subversion, nil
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

	header, _, err := raw.parse(hash)
	if err != nil {
		return BlockHeader{}, fmt.Errorf("getblockheader: %w", err)
	}

	return header, nil
}

// GetBlock returns the block with the given hash with the prevouts of every input
// (getblock <hash> 3). An unknown hash is ErrNotFound.
//
// The answer is checked before it is returned, as the endpoint may be a third-party provider.
// Verified, with ErrInvalidResponse otherwise: the answer is for the requested block (the hash
// in it is the requested one and the 80-byte header rebuilt from version, previous hash, Merkle
// root, time, bits and nonce hashes to it), nTx equals the number of transactions, every
// transaction hashes to its reported txid, those txids give the header's Merkle root, and each
// fee equals prevouts minus outputs, and the witness data (hence the weight) matches the BIP141
// witness commitment of the coinbase (always enforced here: the height is not known to the caller;
// use GetBlockAtHeight when the caller knows it from its own header chain). Not verified: the proof
// of work of the header, the height, confirmations and nextblockhash, and the values and scripts of
// the prevouts (they are the node's
// word; GetBlock only keeps them consistent with the fee). A block that is
// not on the best chain any more is ErrNotOnBestChain. bitcoind leaves the prevouts out when it
// has no undo data for the block (a pruned block); GetBlock then fails with
// ErrPrevoutsUnavailable instead of returning a block the indexer cannot use.
func (c *BitcoindClient) GetBlock(ctx context.Context, hash chainhash.Hash) (*Block, error) {
	return c.getBlock(ctx, hash, -1)
}

// GetBlockAtHeight is GetBlock for a caller that knows the height of the block from its own chain
// linkage (previous hashes verified back to an anchor), not from the node. A block the node reports
// at another height is ErrInvalidResponse. The height, not the node's answer, decides whether the
// witness commitment applies: it is skipped only for a height below the SegWit activation of the
// configured network. Plain GetBlock never skips it.
func (c *BitcoindClient) GetBlockAtHeight(ctx context.Context, hash chainhash.Hash, height int64) (*Block, error) {
	if height < 0 {
		return nil, fmt.Errorf("getblock %s: %w: negative expected height %d", hash, ErrInvalidResponse, height)
	}

	return c.getBlock(ctx, hash, height)
}

// getBlock fetches and checks a block; expected is the caller's own height for it, or -1.
func (c *BitcoindClient) getBlock(ctx context.Context, hash chainhash.Hash, expected int64) (*Block, error) {
	var raw rawBlock
	if err := c.call(ctx, "getblock", &raw, hash.String(), blockVerbosityWithPrevouts); err != nil {
		return nil, notFoundOnCode(err, rpcCodeInvalidAddressOrKey)
	}

	header, merkle, err := raw.parse(hash)
	if err != nil {
		return nil, fmt.Errorf("getblock: %w", err)
	}

	if header.Confirmations < 1 {
		return nil, fmt.Errorf("getblock %s: %w", hash, ErrNotOnBestChain)
	}

	if expected >= 0 && header.Height != expected {
		return nil, fmt.Errorf("getblock %s: %w: the node reports height %d, the caller's chain has %d",
			hash, ErrInvalidResponse, header.Height, expected)
	}

	if header.TxCount != int64(len(raw.Tx)) {
		return nil, fmt.Errorf("getblock %s: %w: nTx is %d but %d transactions came back",
			hash, ErrInvalidResponse, header.TxCount, len(raw.Tx))
	}

	block := &Block{BlockHeader: header, Txs: make([]BlockTx, 0, len(raw.Tx))}
	txids := make([]chainhash.Hash, 0, len(raw.Tx))

	for i, rtx := range raw.Tx {
		btx, err := parseBlockTx(rtx.Hex, rtx.Txid, rtx.Fee, i == 0)
		if err != nil {
			return nil, fmt.Errorf("getblock %s: tx %d: %w", hash, i, err)
		}

		txids = append(txids, btx.Txid)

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

			if err := checkFee(&btx, rtx.Fee != ""); err != nil {
				return nil, fmt.Errorf("getblock %s: tx %d: %w", hash, i, err)
			}
		}

		block.Txs = append(block.Txs, btx)
	}

	root, err := merkleRoot(txids)
	if err != nil {
		return nil, fmt.Errorf("getblock %s: %w", hash, err)
	}

	if root != merkle {
		return nil, fmt.Errorf("getblock %s: %w: transactions hash to Merkle root %s, header says %s",
			hash, ErrInvalidResponse, root, merkle)
	}

	if expected >= 0 && expected < segwitHeight(c.cfg.Network) {
		// Before SegWit there is no commitment rule, and no witness data either: a provider could
		// otherwise attach witness stacks (txid and Merkle root do not cover them) to move the weight.
		for i := range block.Txs {
			for _, in := range block.Txs[i].Tx.TxIn {
				if len(in.Witness) > 0 {
					return nil, fmt.Errorf("getblock %s: %w: transaction %d has witness data before SegWit activation",
						hash, ErrInvalidWitnessCommitment, i)
				}
			}
		}

		return block, nil
	}

	if err := checkWitnessCommitment(block); err != nil {
		return nil, fmt.Errorf("getblock %s: %w", hash, err)
	}

	return block, nil
}

// mainnetSegwitHeight is the height at which SegWit (BIP141) activated on mainnet.
const mainnetSegwitHeight = 481_824

// segwitHeight is the first height at which the witness commitment rules apply: the other networks
// supported here started with SegWit active.
func segwitHeight(network common.Network) int64 {
	if network == common.NetworkMainnet {
		return mainnetSegwitHeight
	}

	return 0
}

// witnessCommitmentHeader is the prefix of the coinbase output that holds the witness commitment
// (BIP141): OP_RETURN, a push of 36 bytes, and the tag 0xaa21a9ed.
var witnessCommitmentHeader = []byte{0x6a, 0x24, 0xaa, 0x21, 0xa9, 0xed}

// checkWitnessCommitment authenticates the witness data of a block, and with it the weight of its
// transactions: the coinbase commits to the Merkle root of the wtxids (the coinbase's own is
// zero) together with its witness reserved value (BIP141). A block with a witness commitment must
// match it; a block without one is valid only when none of its transactions has witness data. The
// outputs the commitment protects are the node's word no more than the txids are; the prevout
// values are not authenticated (see Block).
func checkWitnessCommitment(block *Block) error {
	coinbase := block.Txs[0].Tx

	var commitment []byte

	for _, out := range coinbase.TxOut { // the last matching output counts
		if len(out.PkScript) >= len(witnessCommitmentHeader)+chainhash.HashSize &&
			bytes.HasPrefix(out.PkScript, witnessCommitmentHeader) {
			commitment = out.PkScript[len(witnessCommitmentHeader) : len(witnessCommitmentHeader)+chainhash.HashSize]
		}
	}

	if commitment == nil {
		for i := range block.Txs {
			for _, in := range block.Txs[i].Tx.TxIn {
				if len(in.Witness) > 0 {
					return fmt.Errorf("%w: transaction %d has witness data but the block has no witness commitment",
						ErrInvalidWitnessCommitment, i)
				}
			}
		}

		return nil
	}

	if len(coinbase.TxIn) != 1 || len(coinbase.TxIn[0].Witness) != 1 ||
		len(coinbase.TxIn[0].Witness[0]) != chainhash.HashSize {
		return fmt.Errorf("%w: the coinbase has no 32 byte witness reserved value", ErrInvalidWitnessCommitment)
	}

	wtxids := make([]chainhash.Hash, len(block.Txs))
	for i := 1; i < len(block.Txs); i++ {
		wtxids[i] = block.Txs[i].Tx.WitnessHash()
	}

	root, err := merkleRoot(wtxids)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidWitnessCommitment, err)
	}

	want := chainhash.DoubleHashH(append(root[:], coinbase.TxIn[0].Witness[0]...))
	if !bytes.Equal(want[:], commitment) {
		return fmt.Errorf("%w: the witness data of the block does not match the commitment in its coinbase",
			ErrInvalidWitnessCommitment)
	}

	return nil
}

// checkFee verifies the fee of a non-coinbase transaction against its prevouts: it must be what
// the prevouts hold minus what the outputs take, and is derived from them when the node sent
// none.
func checkFee(btx *BlockTx, feeReported bool) error {
	var in, out int64

	for _, prevout := range btx.Prevouts {
		in += prevout.Value // each is at most the supply (btcToSats), so a sum cannot wrap before the check below

		if in > maxSatoshi {
			return fmt.Errorf("%w: prevouts hold more than the supply", ErrInvalidResponse)
		}
	}

	for _, txOut := range btx.Tx.TxOut {
		if txOut.Value < 0 || txOut.Value > maxSatoshi {
			return fmt.Errorf("%w: output value %d", ErrInvalidResponse, txOut.Value)
		}

		if out += txOut.Value; out > maxSatoshi {
			return fmt.Errorf("%w: outputs hold more than the supply", ErrInvalidResponse)
		}
	}

	if in < out {
		return fmt.Errorf("%w: outputs (%d) exceed the prevouts (%d)", ErrInvalidResponse, out, in)
	}

	if !feeReported {
		btx.Fee = in - out

		return nil
	}

	if btx.Fee != in-out {
		return fmt.Errorf("%w: fee %d, but prevouts minus outputs is %d", ErrInvalidResponse, btx.Fee, in-out)
	}

	return nil
}

// parseBlockTx decodes the raw hex of a transaction and checks it against the reported txid.
// The fee is 0 for the coinbase, which has none.
func parseBlockTx(rawHex, txid string, fee json.Number, first bool) (BlockTx, error) {
	tx, err := decodeTx(rawHex)
	if err != nil {
		return BlockTx{}, err
	}

	if got := tx.TxHash().String(); got != txid {
		return BlockTx{}, fmt.Errorf("%w: txid %s does not match the transaction hex (%s)", ErrInvalidResponse, txid, got)
	}

	btx := BlockTx{Tx: tx, Txid: tx.TxHash(), Coinbase: first}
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
