package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/hashicorp/go-hclog"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/common"
)

// maxEsploraResponse caps a response body; the largest answer used is an address's UTXO list.
const maxEsploraResponse = 32 << 20

var _ ITxProvider = (*EsploraClient)(nil)

// EsploraClient reads the chain and broadcasts transactions through an Esplora-style REST API
// (blockstream.info, mempool.space or a self-hosted electrs/mempool), for the website, which
// runs no node. It uses these routes:
//
//	GET  /address/:addr/utxo   GetUtxos
//	GET  /blocks/tip/height    GetTip
//	GET  /blocks/tip/hash      GetTip
//	GET  /fee-estimates        EstimateFeeRate
//	POST /tx                   Broadcast
//	GET  /tx/:txid/hex         GetTx
//	GET  /tx/:txid/status      GetTxStatus
//
// Requests go through the rate-limited HTTP client of common and the retry policy of the
// config: transport errors, timeouts, 408, 429 and 5xx are retried, any other status is not. A
// EsploraClient is safe for concurrent use.
type EsploraClient struct {
	baseURL    string
	retry      RetryConfig
	logger     hclog.Logger
	httpClient *http.Client
}

// NewEsploraClient validates cfg and returns a client; it makes no request.
func NewEsploraClient(cfg EsploraConfig) (*EsploraClient, error) {
	baseURL, err := cfg.validate()
	if err != nil {
		return nil, err
	}

	logger := cfg.Logger
	if logger == nil {
		logger = hclog.NewNullLogger()
	}

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		rps := cfg.RPS
		if rps == 0 {
			rps = DefaultEsploraRPS
		}

		httpClient = common.NewRateLimitedHTTPClient(rps, logger)
	}

	return &EsploraClient{baseURL: baseURL, retry: cfg.Retry.withDefaults(), logger: logger, httpClient: httpClient}, nil
}

// do sends one request with retries and returns the body of a 2xx response. Any other status
// is an *HTTPStatusError.
func (c *EsploraClient) do(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	return withRetry(ctx, c.retry, c.logger, func(ctx context.Context) ([]byte, error) {
		return c.doOnce(ctx, method, path, body)
	})
}

func (c *EsploraClient) doOnce(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, path, errors.New("invalid request"))
	}

	if body != nil {
		req.Header.Set("Content-Type", "text/plain")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, path, stripRequestURL(err))
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxEsploraResponse+1))
	if err != nil {
		return nil, fmt.Errorf("%s %s: read response: %w", method, path, stripRequestURL(err))
	}

	if len(raw) > maxEsploraResponse {
		return nil, fmt.Errorf("%s %s: response larger than %d bytes", method, path, maxEsploraResponse)
	}

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("%s %s: %w", method, path, newHTTPStatusError(resp.StatusCode, raw))
	}

	return raw, nil
}

// get fetches path and maps a 404 to ErrNotFound.
func (c *EsploraClient) get(ctx context.Context, path string) ([]byte, error) {
	raw, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		var statusErr *HTTPStatusError
		if errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("%w: %w", ErrNotFound, err)
		}

		return nil, err
	}

	return raw, nil
}

func (c *EsploraClient) getJSON(ctx context.Context, path string, out any) error {
	raw, err := c.get(ctx, path)
	if err != nil {
		return err
	}

	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("GET %s: decode response: %w", path, err)
	}

	return nil
}

type esploraStatus struct {
	Confirmed   bool   `json:"confirmed"`
	BlockHeight int64  `json:"block_height"`
	BlockHash   string `json:"block_hash"`
	BlockTime   int64  `json:"block_time"`
}

// GetUtxos lists the unspent outputs of addr (/address/:addr/utxo). The list includes outputs
// of unconfirmed transactions (Utxo.Confirmed false). Esplora servers refuse an address with
// too many outputs (electrs: over 500) with a 400, returned as an *HTTPStatusError.
func (c *EsploraClient) GetUtxos(ctx context.Context, addr string) ([]Utxo, error) {
	var raw []struct {
		Txid   string        `json:"txid"`
		Vout   uint32        `json:"vout"`
		Value  int64         `json:"value"`
		Status esploraStatus `json:"status"`
	}

	if err := c.getJSON(ctx, "/address/"+url.PathEscape(addr)+"/utxo", &raw); err != nil {
		return nil, err
	}

	utxos := make([]Utxo, 0, len(raw))

	for _, u := range raw {
		txid, err := chainhash.NewHashFromStr(u.Txid)
		if err != nil {
			return nil, fmt.Errorf("utxo txid: %w", err)
		}

		utxo := Utxo{OutPoint: *wire.NewOutPoint(txid, u.Vout), Value: u.Value, Confirmed: u.Status.Confirmed}
		if u.Status.Confirmed {
			utxo.BlockHeight = u.Status.BlockHeight
		}

		utxos = append(utxos, utxo)
	}

	return utxos, nil
}

// maxTipAttempts bounds how often GetTip starts over when the tip moves between its requests.
const maxTipAttempts = 3

// GetTip returns the best block from /blocks/tip/hash and /blocks/tip/height. The two are
// separate requests, so the hash is read again at the end and the pair is used only when the
// tip did not change in between.
func (c *EsploraClient) GetTip(ctx context.Context) (Tip, error) {
	for range maxTipAttempts {
		hash, err := c.tipHash(ctx)
		if err != nil {
			return Tip{}, err
		}

		raw, err := c.get(ctx, "/blocks/tip/height")
		if err != nil {
			return Tip{}, err
		}

		height, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
		if err != nil || height < 0 {
			return Tip{}, fmt.Errorf("tip height: invalid response %q", strings.TrimSpace(string(raw)))
		}

		again, err := c.tipHash(ctx)
		if err != nil {
			return Tip{}, err
		}

		if again == hash {
			return Tip{Height: height, Hash: hash}, nil
		}
	}

	return Tip{}, fmt.Errorf("tip kept changing during %d attempts", maxTipAttempts)
}

func (c *EsploraClient) tipHash(ctx context.Context) (chainhash.Hash, error) {
	raw, err := c.get(ctx, "/blocks/tip/hash")
	if err != nil {
		return chainhash.Hash{}, err
	}

	hash, err := chainhash.NewHashFromStr(strings.TrimSpace(string(raw)))
	if err != nil {
		return chainhash.Hash{}, fmt.Errorf("tip hash: %w", err)
	}

	return *hash, nil
}

// EstimateFeeRate returns the rate for confTarget blocks from /fee-estimates, which maps a
// target in blocks to a rate in sat/vB (no conversion needed). Esplora offers a fixed set of
// targets (1 to 25, 144, 504, 1008); when confTarget is not among them the nearest lower
// target is used, which is the same or a higher rate, and the smallest one when confTarget is
// below all. An empty answer is ErrNoFeeEstimate.
func (c *EsploraClient) EstimateFeeRate(ctx context.Context, confTarget int) (FeeRate, error) {
	var estimates map[string]float64
	if err := c.getJSON(ctx, "/fee-estimates", &estimates); err != nil {
		return 0, err
	}

	targets := make([]int, 0, len(estimates))

	for key, rate := range estimates {
		target, err := strconv.Atoi(key)
		if err != nil || target <= 0 || rate <= 0 {
			continue
		}

		targets = append(targets, target)
	}

	if len(targets) == 0 {
		return 0, fmt.Errorf("%w: /fee-estimates is empty", ErrNoFeeEstimate)
	}

	sort.Ints(targets)

	chosen := targets[0]

	for _, target := range targets {
		if target > confTarget {
			break
		}

		chosen = target
	}

	return FeeRate(estimates[strconv.Itoa(chosen)]), nil
}

// Broadcast submits tx with POST /tx. The server relays bitcoind's verdict as a 400 whose body
// quotes the reason, which is mapped to ErrAlreadyInChain, ErrAlreadyKnown or ErrMissingInputs;
// other rejections are an *HTTPStatusError, and are not retried.
func (c *EsploraClient) Broadcast(ctx context.Context, tx *wire.MsgTx) (chainhash.Hash, error) {
	rawTx, err := encodeTx(tx)
	if err != nil {
		return chainhash.Hash{}, err
	}

	raw, err := c.do(ctx, http.MethodPost, "/tx", []byte(rawTx))
	if err != nil {
		return chainhash.Hash{}, err
	}

	txid, err := chainhash.NewHashFromStr(strings.TrimSpace(string(raw)))
	if err != nil {
		return chainhash.Hash{}, fmt.Errorf("broadcast: txid in response: %w", err)
	}

	return *txid, nil
}

// GetTx returns the transaction with the given txid from /tx/:txid/hex, or ErrNotFound.
func (c *EsploraClient) GetTx(ctx context.Context, txid chainhash.Hash) (*wire.MsgTx, error) {
	raw, err := c.get(ctx, "/tx/"+txid.String()+"/hex")
	if err != nil {
		return nil, err
	}

	return decodeTx(strings.TrimSpace(string(raw)))
}

// GetTxStatus returns the state of the transaction from /tx/:txid/status. A transaction the
// server does not know is TxStateNotFound, not an error.
func (c *EsploraClient) GetTxStatus(ctx context.Context, txid chainhash.Hash) (TxStatus, error) {
	var raw esploraStatus

	err := c.getJSON(ctx, "/tx/"+txid.String()+"/status", &raw)

	switch {
	case errors.Is(err, ErrNotFound):
		return TxStatus{State: TxStateNotFound}, nil
	case err != nil:
		return TxStatus{}, err
	case !raw.Confirmed:
		return TxStatus{State: TxStateMempool}, nil
	}

	blockHash, err := chainhash.NewHashFromStr(raw.BlockHash)
	if err != nil {
		return TxStatus{}, fmt.Errorf("tx status: block hash: %w", err)
	}

	return TxStatus{
		State: TxStateConfirmed, BlockHeight: raw.BlockHeight, BlockHash: *blockHash, BlockTime: raw.BlockTime,
	}, nil
}
