package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// The ITxProvider methods of BitcoindClient that are not a call of the indexer or the relayer on
// their own. Broadcast is in bitcoind_relay.go.

// GetUtxos lists the unspent outputs of addr with scantxoutset ("addr(<address>)").
//
// A node keeps no index of outputs by address, so the choices are a watch-only wallet, which
// must be set up and rescanned for every address, or scantxoutset, which needs nothing on the
// node and works for any address. This client uses scantxoutset. It has two limits callers must
// plan for:
//
//   - It walks the whole UTXO set: seconds on testnet4, up to a minute or more on mainnet. Use
//     it for the few addresses the bridge owns, not per user request; the website uses the
//     Esplora backend.
//   - bitcoind runs one scan at a time. A call made during another scan is retried (see
//     ErrScanInProgress).
//
// It reports confirmed outputs only (Utxo.Confirmed is always true): the UTXO set does not hold
// the mempool, so outputs of unconfirmed transactions are missing and outputs that an
// unconfirmed transaction spends are still listed.
func (c *BitcoindClient) GetUtxos(ctx context.Context, addr string) ([]Utxo, error) {
	// An address is alphanumeric; refusing anything else keeps it from altering the descriptor.
	if !isAlphanumeric(addr) {
		return nil, fmt.Errorf("invalid address %q", addr)
	}

	var raw struct {
		Success  bool `json:"success"`
		Unspents []struct {
			Txid   string      `json:"txid"`
			Vout   uint32      `json:"vout"`
			Amount json.Number `json:"amount"`
			Height int64       `json:"height"`
		} `json:"unspents"`
	}

	if err := c.call(ctx, "scantxoutset", &raw, "start", []string{"addr(" + addr + ")"}); err != nil {
		return nil, err
	}

	if !raw.Success {
		return nil, errors.New("scantxoutset did not complete")
	}

	utxos := make([]Utxo, 0, len(raw.Unspents))

	for _, u := range raw.Unspents {
		txid, err := chainhash.NewHashFromStr(u.Txid)
		if err != nil {
			return nil, fmt.Errorf("scantxoutset: txid: %w", err)
		}

		value, err := btcToSats(u.Amount)
		if err != nil {
			return nil, fmt.Errorf("scantxoutset: amount: %w", err)
		}

		utxos = append(utxos, Utxo{
			OutPoint:    *wire.NewOutPoint(txid, u.Vout),
			Value:       value,
			Confirmed:   true,
			BlockHeight: u.Height,
		})
	}

	return utxos, nil
}

// GetTip returns the best block: getbestblockhash, then getblockheader of that hash for its
// height, so the hash and the height belong to the same block even when the tip moves between
// the calls.
func (c *BitcoindClient) GetTip(ctx context.Context) (Tip, error) {
	hash, err := c.GetBestBlockHash(ctx)
	if err != nil {
		return Tip{}, err
	}

	header, err := c.GetBlockHeader(ctx, hash)
	if err != nil {
		return Tip{}, err
	}

	return Tip{Height: header.Height, Hash: hash}, nil
}

// EstimateFeeRate returns the node's estimatesmartfee in sat/vB for confTarget blocks. See
// EstimateSmartFee, ErrNoFeeEstimate.
func (c *BitcoindClient) EstimateFeeRate(ctx context.Context, confTarget int) (FeeRate, error) {
	estimate, err := c.EstimateSmartFee(ctx, confTarget)
	if err != nil {
		return 0, err
	}

	return estimate.FeeRate, nil
}

// GetTx returns the transaction with the given txid with getrawtransaction. bitcoind finds
// transactions in its mempool, and confirmed ones only when it runs with -txindex; otherwise
// those come back as ErrNotFound.
func (c *BitcoindClient) GetTx(ctx context.Context, txid chainhash.Hash) (*wire.MsgTx, error) {
	var rawHex string
	if err := c.call(ctx, "getrawtransaction", &rawHex, txid.String(), false); err != nil {
		return nil, notFoundOnCode(err, rpcCodeInvalidAddressOrKey)
	}

	return decodeTx(rawHex)
}

// GetTxStatus tells where the transaction is: getmempoolentry first and, when the mempool does
// not have it, getrawtransaction (verbose) for the block that holds it plus getblockheader for
// that block's height. Like GetTx it needs -txindex to see confirmed transactions; without it a
// confirmed transaction is reported as TxStateNotFound.
func (c *BitcoindClient) GetTxStatus(ctx context.Context, txid chainhash.Hash) (TxStatus, error) {
	_, err := c.GetMempoolEntry(ctx, txid)

	switch {
	case err == nil:
		return TxStatus{State: TxStateMempool}, nil
	case !errors.Is(err, ErrNotFound):
		return TxStatus{}, err
	}

	var raw struct {
		BlockHash string `json:"blockhash"`
		BlockTime int64  `json:"blocktime"`
	}

	if err := c.call(ctx, "getrawtransaction", &raw, txid.String(), true); err != nil {
		if errors.Is(notFoundOnCode(err, rpcCodeInvalidAddressOrKey), ErrNotFound) {
			return TxStatus{State: TxStateNotFound}, nil
		}

		return TxStatus{}, err
	}

	if raw.BlockHash == "" {
		// The transaction reached the mempool again after the mempool check, or the node
		// reports it without a block: either way it is not confirmed.
		return TxStatus{State: TxStateMempool}, nil
	}

	blockHash, err := parseHash("getrawtransaction", raw.BlockHash)
	if err != nil {
		return TxStatus{}, err
	}

	header, err := c.GetBlockHeader(ctx, blockHash)
	if err != nil {
		return TxStatus{}, err
	}

	return TxStatus{
		State: TxStateConfirmed, BlockHeight: header.Height, BlockHash: blockHash, BlockTime: raw.BlockTime,
	}, nil
}

func isAlphanumeric(s string) bool {
	if s == "" {
		return false
	}

	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') {
			return false
		}
	}

	return true
}
