package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/hashicorp/go-hclog"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/common"
)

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
// config: transport errors, timeouts, 408, 429 and 5xx are retried, any other status is not.
// The server is not trusted: a transaction that does not hash to the txid asked for, a broadcast
// answered with another txid, an amount above the supply and a fee rate above the cap are
// errors (ErrInvalidResponse). An EsploraClient is safe for concurrent use.
type EsploraClient struct {
	baseURL     string
	base        *url.URL
	redact      bool
	retry       RetryConfig
	maxFeeRate  FeeRate
	maxResponse int64
	logger      hclog.Logger
	httpClient  *http.Client
}

// String shows the client without its base URL, which may hold an API key.
func (c *EsploraClient) String() string {
	return "EsploraClient{host: " + hostOf(c.baseURL) + "}"
}

// GoString is String, so %#v does not print the base URL either.
func (c *EsploraClient) GoString() string {
	return c.String()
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

		// No client-wide timeout: Retry.Timeout bounds every attempt.
		httpClient = common.NewHTTPClient(rps, nil, 0, logger)
	}

	base, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("%w: baseUrl", ErrInvalidConfig)
	}

	client := &EsploraClient{
		base: base, redact: urlHasSecret(base), baseURL: baseURL, retry: cfg.Retry.withDefaults(),
		logger: logger, httpClient: httpClient,
		maxFeeRate: cfg.MaxFeeRate, maxResponse: cfg.MaxResponseBytes,
	}

	if client.maxResponse == 0 {
		client.maxResponse = DefaultMaxEsploraResponseBytes
	}

	return client, nil
}

// do sends one request with retries; consume reads the body of a 2xx response (at most the
// configured size) and is called again on a retry. Any other status is an *HTTPStatusError with
// the start of the body. route is the label of the request for logs and errors, such as
// "/address/:addr/utxo": the real path may hold the address, a txid, and the API key of the base
// URL, and is never logged.
func (c *EsploraClient) do(
	ctx context.Context, method, route, path string, body []byte, consume func(io.Reader) error,
) error {
	ctx = common.WithRouteLabel(ctx, method+" "+route)

	_, err := withRetry(ctx, c.retry, c.logger, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, c.doOnce(ctx, method, route, path, body, consume)
	})

	return err
}

func (c *EsploraClient) doOnce(
	ctx context.Context, method, route, path string, body []byte, consume func(io.Reader) error,
) error {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.requestURL(path), reader)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, route, errors.New("invalid request"))
	}

	if body != nil {
		req.Header.Set("Content-Type", "text/plain")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, route, stripRequestURL(err))
	}
	defer resp.Body.Close()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		excerpt, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))

		return fmt.Errorf("%s %s: %w", method, route, newHTTPStatusError(resp.StatusCode, excerpt, c.redact))
	}

	// One byte over the cap tells that the response was cut.
	limited := &io.LimitedReader{R: resp.Body, N: c.maxResponse + 1}
	consumeErr := consume(limited)

	if limited.N <= 0 {
		return fmt.Errorf("%s %s: response larger than %d bytes", method, route, c.maxResponse)
	}

	if consumeErr != nil {
		return fmt.Errorf("%s %s: %w", method, route, decodeError(consumeErr))
	}

	return nil
}

// requestURL joins an escaped route path onto the base URL: the base path and query are kept,
// and a trailing slash of the base path does not double.
func (c *EsploraClient) requestURL(escapedPath string) string {
	u := *c.base
	basePath, baseEscaped := u.Path, u.EscapedPath()

	// The trailing slash is trimmed from both forms, but only when they still describe the same
	// path afterwards: a base path that ends in an escaped slash ("%2F") keeps it.
	trimmedPath, trimmedEscaped := strings.TrimRight(basePath, "/"), strings.TrimRight(baseEscaped, "/")
	if unescaped, err := url.PathUnescape(trimmedEscaped); err == nil && unescaped == trimmedPath {
		basePath, baseEscaped = trimmedPath, trimmedEscaped
	}

	plain, err := url.PathUnescape(escapedPath)
	if err != nil {
		plain = escapedPath
	}

	u.Path = basePath + plain
	u.RawPath = baseEscaped + escapedPath

	return u.String()
}

// notFoundOnStatus maps a 404 to ErrNotFound.
func notFoundOnStatus(err error) error {
	var statusErr *HTTPStatusError
	if errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%w: %w", ErrNotFound, err)
	}

	return err
}

// get fetches path and returns its body; a 404 is ErrNotFound.
func (c *EsploraClient) get(ctx context.Context, route, path string) ([]byte, error) {
	var raw []byte

	err := c.do(ctx, http.MethodGet, route, path, nil, func(r io.Reader) error {
		var readErr error

		raw, readErr = io.ReadAll(r)

		return readErr
	})
	if err != nil {
		return nil, notFoundOnStatus(err)
	}

	return raw, nil
}

// getJSON fetches path and decodes the JSON body into out (a pointer) while it streams in. Every
// attempt decodes into a value of its own, copied to out only when it succeeded; a 404 is
// ErrNotFound.
func (c *EsploraClient) getJSON(ctx context.Context, route, path string, out any) error {
	err := c.do(ctx, http.MethodGet, route, path, nil, func(r io.Reader) error {
		fresh := reflect.New(reflect.TypeOf(out).Elem())
		if err := json.NewDecoder(r).Decode(fresh.Interface()); err != nil {
			return fmt.Errorf("decode response: %w", decodeError(err))
		}

		reflect.ValueOf(out).Elem().Set(fresh.Elem())

		return nil
	})

	return notFoundOnStatus(err)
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

	if err := c.getJSON(ctx, "/address/:addr/utxo", "/address/"+url.PathEscape(addr)+"/utxo", &raw); err != nil {
		return nil, err
	}

	utxos := make([]Utxo, 0, len(raw))

	for _, u := range raw {
		txid, err := chainhash.NewHashFromStr(u.Txid)
		if err != nil {
			return nil, fmt.Errorf("utxo txid: %w", err)
		}

		if u.Value < 0 || u.Value > maxSatoshi {
			return nil, fmt.Errorf("%w: utxo value %d", ErrInvalidResponse, u.Value)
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

		raw, err := c.get(ctx, "/blocks/tip/height", "/blocks/tip/height")
		if err != nil {
			return Tip{}, err
		}

		height, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
		if err != nil || height < 0 {
			return Tip{}, fmt.Errorf("%w: tip height is not a number", ErrInvalidResponse)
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
	raw, err := c.get(ctx, "/blocks/tip/hash", "/blocks/tip/hash")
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
	if err := c.getJSON(ctx, "/fee-estimates", "/fee-estimates", &estimates); err != nil {
		return 0, err
	}

	targets := make([]int, 0, len(estimates))

	for key, rate := range estimates {
		target, err := strconv.Atoi(key)
		if err != nil || target <= 0 || rate <= 0 || math.IsNaN(rate) || math.IsInf(rate, 0) {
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

	rate, err := checkFeeRate(FeeRate(estimates[strconv.Itoa(chosen)]), c.maxFeeRate)
	if err != nil {
		return 0, fmt.Errorf("fee-estimates: %w", err)
	}

	return rate, nil
}

// Broadcast submits tx with POST /tx. The server relays bitcoind's verdict as a 400 whose body
// quotes the reason, which is mapped to ErrAlreadyInChain, ErrAlreadyKnown or ErrMissingInputs;
// other rejections are an *HTTPStatusError, and are not retried. With ErrAlreadyKnown or
// ErrAlreadyInChain the txid computed from tx is returned along with the error. A server that
// answers with another txid than tx's is an ErrInvalidResponse.
func (c *EsploraClient) Broadcast(ctx context.Context, tx *wire.MsgTx) (chainhash.Hash, error) {
	rawTx, err := encodeTx(tx)
	if err != nil {
		return chainhash.Hash{}, err
	}

	var raw []byte

	err = c.do(ctx, http.MethodPost, "/tx", "/tx", []byte(rawTx), func(r io.Reader) error {
		var readErr error

		raw, readErr = io.ReadAll(r)

		return readErr
	})
	if err != nil {
		return broadcastResult(tx, err)
	}

	txid, err := chainhash.NewHashFromStr(strings.TrimSpace(string(raw)))
	if err != nil {
		return chainhash.Hash{}, fmt.Errorf("broadcast: txid in response: %w", err)
	}

	if *txid != tx.TxHash() {
		return chainhash.Hash{}, fmt.Errorf("broadcast: %w: server returned txid %s for transaction %s",
			ErrInvalidResponse, txid, tx.TxHash())
	}

	return *txid, nil
}

// GetTx returns the transaction with the given txid from /tx/:txid/hex, or ErrNotFound.
func (c *EsploraClient) GetTx(ctx context.Context, txid chainhash.Hash) (*wire.MsgTx, error) {
	raw, err := c.get(ctx, "/tx/:txid/hex", "/tx/"+txid.String()+"/hex")
	if err != nil {
		return nil, err
	}

	tx, err := decodeTx(strings.TrimSpace(string(raw)))
	if err != nil {
		return nil, err
	}

	if err := checkTxID(tx, txid); err != nil {
		return nil, err
	}

	return tx, nil
}

// GetTxStatus returns the state of the transaction from /tx/:txid/status. A transaction the
// server does not know is TxStateNotFound, not an error.
func (c *EsploraClient) GetTxStatus(ctx context.Context, txid chainhash.Hash) (TxStatus, error) {
	var raw esploraStatus

	err := c.getJSON(ctx, "/tx/:txid/status", "/tx/"+txid.String()+"/status", &raw)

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
