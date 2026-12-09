package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptrace"
	"sync/atomic"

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
// An attempt is bounded by BitcoindConfig.ScanTimeout (default 5 minutes), not by the shorter
// timeout of other calls. When an attempt whose start request was written to the node runs out
// of time, or ctx ends, the scan is aborted on the node (scantxoutset "abort", best effort, in
// the background so the call returns at once) and the call fails without another attempt, so a
// slow scan is not started over and over. An attempt that never reached the node (held back by
// the rate limiter, the dial or the TLS handshake) aborts nothing, and is retried like any
// other call. Where several processes share one node, a scan that is running there may be
// another process's: it is aborted only if this client's own start request was sent.
//
// It reports confirmed outputs only (Utxo.Confirmed is always true): the UTXO set does not hold
// the mempool, so outputs of unconfirmed transactions are missing and outputs that an
// unconfirmed transaction spends are still listed.
func (c *BitcoindClient) GetUtxos(ctx context.Context, addr string) ([]Utxo, error) {
	// An address is alphanumeric; refusing anything else keeps it from altering the descriptor.
	if !isAlphanumeric(addr) {
		return nil, fmt.Errorf("invalid address %q", addr)
	}

	var raw scanResult

	scanCfg := c.retry
	scanCfg.Timeout = c.scanTimeout

	_, err := withRetry(ctx, scanCfg, c.logger, func(attemptCtx context.Context) (struct{}, error) {
		raw = scanResult{}

		// Note whether the start request reached the node: only then can a scan of ours be
		// running there.
		var sent atomic.Bool

		traced := httptrace.WithClientTrace(attemptCtx, &httptrace.ClientTrace{
			WroteRequest: func(info httptrace.WroteRequestInfo) {
				if info.Err == nil {
					sent.Store(true)
				}
			},
		})

		err := c.callOnce(traced, "scantxoutset", &raw, []any{"start", []string{"addr(" + addr + ")"}})
		if err != nil && attemptCtx.Err() != nil && sent.Load() {
			// The attempt ran out of time or the caller gave up while the node was scanning:
			// stop the scan and do not start another one.
			go c.abortScan() //nolint:gosec // the abort has to outlive the cancelled request context

			return struct{}{}, &permanentError{err}
		}

		return struct{}{}, err
	})
	if err != nil {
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

// scanResult is the part of a scantxoutset answer GetUtxos uses.
type scanResult struct {
	Success  bool `json:"success"`
	Unspents []struct {
		Txid   string      `json:"txid"`
		Vout   uint32      `json:"vout"`
		Amount json.Number `json:"amount"`
		Height int64       `json:"height"`
	} `json:"unspents"`
}

// abortScan asks the node to stop a running scantxoutset. It is best effort and runs in its own
// goroutine with its own short deadline, because the context of the call it follows is already
// done and the caller must not wait for it; the deadline ends the goroutine.
func (c *BitcoindClient) abortScan() {
	ctx, cancel := context.WithTimeout(context.Background(), abortScanTimeout)
	defer cancel()

	if err := c.callOnce(ctx, "scantxoutset", nil, []any{"abort"}); err != nil {
		c.logger.Warn("could not abort scantxoutset", "err", err)
	}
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
// transactions in its mempool, and confirmed ones only when it runs with -txindex; a node
// without it answers ErrTxIndexRequired for a transaction that is not in its mempool. An unknown
// txid is ErrNotFound. The returned transaction is checked to hash to txid.
func (c *BitcoindClient) GetTx(ctx context.Context, txid chainhash.Hash) (*wire.MsgTx, error) {
	var rawHex string
	if err := c.call(ctx, "getrawtransaction", &rawHex, txid.String(), false); err != nil {
		if err = txIndexRequired(err); errors.Is(err, ErrTxIndexRequired) {
			return nil, err
		}

		return nil, notFoundOnCode(err, rpcCodeInvalidAddressOrKey)
	}

	tx, err := decodeTx(rawHex)
	if err != nil {
		return nil, err
	}

	if err := checkTxID(tx, txid); err != nil {
		return nil, err
	}

	return tx, nil
}

// checkTxID fails with ErrInvalidResponse when tx is not the transaction with the given txid.
func checkTxID(tx *wire.MsgTx, txid chainhash.Hash) error {
	if got := tx.TxHash(); got != txid {
		return fmt.Errorf("%w: asked for transaction %s, got %s", ErrInvalidResponse, txid, got)
	}

	return nil
}

// GetTxStatus tells where the transaction is: getmempoolentry first and, when the mempool does
// not have it, getrawtransaction (verbose) for the block that holds it plus getblockheader for
// that block's height. Like GetTx it needs -txindex to see confirmed transactions; without it a
// transaction that is not in the mempool is reported as ErrTxIndexRequired. A transaction whose
// block is no longer on the best chain is not reported as confirmed.
func (c *BitcoindClient) GetTxStatus(ctx context.Context, txid chainhash.Hash) (TxStatus, error) {
	_, err := c.GetMempoolEntry(ctx, txid)

	switch {
	case err == nil:
		return TxStatus{State: TxStateMempool}, nil
	case !errors.Is(err, ErrNotFound):
		return TxStatus{}, err
	}

	var raw struct {
		Txid      string `json:"txid"`
		BlockHash string `json:"blockhash"`
		BlockTime int64  `json:"blocktime"`
	}

	if err := c.call(ctx, "getrawtransaction", &raw, txid.String(), true); err != nil {
		err = txIndexRequired(err)
		if errors.Is(notFoundOnCode(err, rpcCodeInvalidAddressOrKey), ErrNotFound) && !errors.Is(err, ErrTxIndexRequired) {
			return TxStatus{State: TxStateNotFound}, nil
		}

		return TxStatus{}, err
	}

	if raw.Txid != txid.String() {
		return TxStatus{}, fmt.Errorf("%w: asked for transaction %s, got %s", ErrInvalidResponse, txid, raw.Txid)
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

	if header.Confirmations < 1 {
		// The block is stale: a reorg took it off the best chain although the index still
		// maps the transaction to it. The transaction is in the mempool again, or gone.
		if _, err := c.GetMempoolEntry(ctx, txid); err == nil {
			return TxStatus{State: TxStateMempool}, nil
		} else if !errors.Is(err, ErrNotFound) {
			return TxStatus{}, err
		}

		return TxStatus{State: TxStateNotFound}, nil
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
