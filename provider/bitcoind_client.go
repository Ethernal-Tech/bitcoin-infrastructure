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
	"reflect"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hashicorp/go-hclog"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/common"
)

const (
	defaultScanTimeout = 5 * time.Minute
	// abortScanTimeout bounds the best-effort scantxoutset abort after a scan was given up.
	abortScanTimeout = 5 * time.Second
)

var _ ITxProvider = (*BitcoindClient)(nil)

// BitcoindClient talks to bitcoind over JSON-RPC. It makes exactly the calls the bridge needs,
// grouped by who needs them:
//
//   - indexer: getblockhash, getblock (verbosity 3), getblockheader, getbestblockhash;
//   - relayer: sendrawtransaction, getmempoolentry, getrawmempool, estimatesmartfee,
//     testmempoolaccept, submitpackage;
//   - ITxProvider on top of those: see the method documentation. Besides the calls above it
//     uses scantxoutset (GetUtxos) and getrawtransaction (GetTx, GetTxStatus).
//
// bitcoind 29 or newer is required (TRUC and pay-to-anchor relay for submitpackage). GetTx and
// GetTxStatus find confirmed transactions only on a node that runs with -txindex; without it
// they return ErrTxIndexRequired. A hosted provider that does not offer a method makes it
// return ErrMethodNotFound.
//
// Every call goes through the retry policy of the config. A BitcoindClient is safe for
// concurrent use.
type BitcoindClient struct {
	cfg         BitcoindConfig
	retry       RetryConfig
	scanTimeout time.Duration
	maxFeeRate  FeeRate
	maxResponse int64
	logger      hclog.Logger
	httpClient  *http.Client
	nextID      atomic.Uint64
	// redactBodies is set when the URL holds a secret: HTTP error bodies of the endpoint, which
	// may echo the URL, are not kept.
	redactBodies bool
	// scrubber removes the secret fragments of the URL from RPC error messages.
	scrubber *strings.Replacer
}

// String shows the client without its configuration, which holds credentials.
func (c *BitcoindClient) String() string {
	return "BitcoindClient{host: " + hostOf(c.cfg.URL) + "}"
}

// GoString is String, so %#v does not print the configuration either.
func (c *BitcoindClient) GoString() string {
	return c.String()
}

// NewBitcoindClient validates cfg and returns a client; it makes no request.
func NewBitcoindClient(cfg BitcoindConfig) (*BitcoindClient, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}

	logger := cfg.Logger
	if logger == nil {
		logger = hclog.NewNullLogger()
	}

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		tlsCfg, err := cfg.TLS.build()
		if err != nil {
			return nil, err
		}

		if cfg.TLS.InsecureSkipVerify {
			logger.Warn("TLS certificate verification is turned off", "host", hostOf(cfg.URL))
		}

		// No client-wide timeout: every attempt is bounded by its context, so a slow
		// verbosity-3 block or a UTXO scan is not cut short.
		httpClient = common.NewHTTPClient(cfg.RPS, tlsCfg, 0, logger)
	}

	client := &BitcoindClient{
		cfg:         cfg,
		retry:       cfg.Retry.withDefaults(),
		scanTimeout: cfg.ScanTimeout,
		maxFeeRate:  cfg.MaxFeeRate,
		maxResponse: cfg.MaxResponseBytes,
		logger:      logger,
		httpClient:  httpClient,
	}

	if u, err := url.Parse(cfg.URL); err == nil {
		client.redactBodies = urlHasSecret(u)
		client.scrubber = newScrubber(u)
	}

	if client.scanTimeout == 0 {
		client.scanTimeout = defaultScanTimeout
	}

	if client.maxFeeRate == 0 {
		client.maxFeeRate = DefaultMaxFeeRate
	}

	if client.maxResponse == 0 {
		client.maxResponse = DefaultMaxRPCResponseBytes
	}

	return client, nil
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      uint64 `json:"id"`
	Method  string `json:"method"`
	Params  []any  `json:"params"`
}

type rpcResponse struct {
	// Result is the caller's output value; the decoder writes the result straight into it.
	Result any       `json:"result"`
	Error  *RPCError `json:"error"`
}

// headBuffer keeps the first bytes written to it, for the error message of a response that is
// not JSON.
type headBuffer struct{ buf []byte }

func (h *headBuffer) Write(p []byte) (int, error) {
	if room := maxErrorBody - len(h.buf); room > 0 {
		h.buf = append(h.buf, p[:min(room, len(p))]...)
	}

	return len(p), nil
}

// call runs one JSON-RPC method, with retries, and decodes the result into out (skipped when
// out is nil).
func (c *BitcoindClient) call(ctx context.Context, method string, out any, params ...any) error {
	if params == nil {
		params = []any{}
	}

	_, err := withRetry(ctx, c.retry, c.logger, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, c.callOnce(ctx, method, out, params)
	})

	return err
}

func (c *BitcoindClient) callOnce(ctx context.Context, method string, out any, params []any) error {
	// JSON-RPC 1.0 is the dialect every bitcoind version and hosted proxy accepts.
	body, err := json.Marshal(rpcRequest{JSONRPC: "1.0", ID: c.nextID.Add(1), Method: method, Params: params})
	if err != nil {
		return fmt.Errorf("%s: encode request: %w", method, err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.URL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("%s: build request: %w", method, errors.New("invalid url"))
	}

	req.Header.Set("Content-Type", "application/json")

	user, password, ok, err := c.cfg.authorization()
	if err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}

	if ok {
		req.SetBasicAuth(user, password)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("%s: %w", method, stripRequestURL(err))
	}
	defer resp.Body.Close()

	// Decode straight from the body, so a block is not held twice. One byte over the cap
	// tells that the response was cut.
	limited := &io.LimitedReader{R: resp.Body, N: c.maxResponse + 1}
	head := &headBuffer{}
	// Every attempt decodes into a value of its own and the result is copied to out only when
	// the attempt succeeded, so a failed attempt (a 503 that still carried a JSON result)
	// cannot leave fields behind for the next one.
	decoded := rpcResponse{}

	var fresh reflect.Value

	if out != nil {
		fresh = reflect.New(reflect.TypeOf(out).Elem())
		decoded.Result = fresh.Interface()
	}

	// bitcoind answers RPC errors with HTTP 404 or 500 and a JSON body, so the body decides
	// before the status does.
	decodeErr := json.NewDecoder(io.TeeReader(limited, head)).Decode(&decoded)
	if decodeErr != nil {
		// The decoder stops at the first byte that is not JSON, possibly before it has read the
		// whole of a short body; the excerpt of the error is completed here.
		_, _ = io.Copy(io.Discard, io.TeeReader(io.LimitReader(limited, maxErrorBody), head))
	}

	switch {
	case limited.N <= 0:
		return fmt.Errorf("%s: response larger than %d bytes", method, c.maxResponse)
	case decodeErr != nil && resp.StatusCode != http.StatusOK:
		return fmt.Errorf("%s: %w", method, newHTTPStatusError(resp.StatusCode, head.buf, c.redactBodies))
	case decodeErr != nil:
		return fmt.Errorf("%s: decode response: %w", method, decodeError(decodeErr))
	case decoded.Error != nil:
		decoded.Error.method = method
		decoded.Error.classify()

		if c.scrubber != nil {
			decoded.Error.Message = c.scrubber.Replace(decoded.Error.Message)
		}

		return decoded.Error
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("%s: %w", method, newHTTPStatusError(resp.StatusCode, head.buf, c.redactBodies))
	}

	if out != nil {
		reflect.ValueOf(out).Elem().Set(fresh.Elem())
	}

	return nil
}
