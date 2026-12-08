package provider

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/hashicorp/go-hclog"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/common"
)

// maxRPCResponse caps a response body. A verbosity-3 block of 4 MWU is about 30 MB of JSON.
const maxRPCResponse = 256 << 20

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
// bitcoind 29 or newer is required (TRUC and pay-to-anchor relay for submitpackage). A hosted
// provider that does not offer a method makes it return ErrMethodNotFound.
//
// Every call goes through the retry policy of the config. A BitcoindClient is safe for
// concurrent use.
type BitcoindClient struct {
	cfg        BitcoindConfig
	retry      RetryConfig
	logger     hclog.Logger
	httpClient *http.Client
	nextID     atomic.Uint64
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

		httpClient = newRPCHTTPClient(cfg.RPS, tlsCfg, logger)
	}

	return &BitcoindClient{
		cfg:        cfg,
		retry:      cfg.Retry.withDefaults(),
		logger:     logger,
		httpClient: httpClient,
	}, nil
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      uint64 `json:"id"`
	Method  string `json:"method"`
	Params  []any  `json:"params"`
}

type rpcResponse struct {
	Result json.RawMessage `json:"result"`
	Error  *RPCError       `json:"error"`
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

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxRPCResponse+1))
	if err != nil {
		return fmt.Errorf("%s: read response: %w", method, stripRequestURL(err))
	}

	if len(raw) > maxRPCResponse {
		return fmt.Errorf("%s: response larger than %d bytes", method, maxRPCResponse)
	}

	// bitcoind answers RPC errors with HTTP 404 or 500 and a JSON body, so the body decides
	// before the status does.
	var decoded rpcResponse
	if err := json.Unmarshal(raw, &decoded); err != nil {
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("%s: %w", method, newHTTPStatusError(resp.StatusCode, raw))
		}

		return fmt.Errorf("%s: decode response: %w", method, err)
	}

	if decoded.Error != nil {
		decoded.Error.method = method
		decoded.Error.classify()

		return decoded.Error
	}

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %w", method, newHTTPStatusError(resp.StatusCode, raw))
	}

	if out == nil {
		return nil
	}

	if err := json.Unmarshal(decoded.Result, out); err != nil {
		return fmt.Errorf("%s: decode result: %w", method, err)
	}

	return nil
}

// newRPCHTTPClient builds the HTTP client of a node: the rate limiting and 429 logging of
// common, with the TLS settings of the config. It has no client-wide timeout; every attempt
// is bounded by its context, so a slow verbosity-3 block is not cut short.
func newRPCHTTPClient(rps int, tlsCfg *tls.Config, logger hclog.Logger) *http.Client {
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		TLSClientConfig:       tlsCfg,
		ForceAttemptHTTP2:     true,
		MaxIdleConnsPerHost:   rpcMaxIdleConns,
		IdleConnTimeout:       rpcIdleConnTimeout,
		TLSHandshakeTimeout:   rpcTLSHandshakeTimeout,
		ResponseHeaderTimeout: 0,
	}

	var base http.RoundTripper = transport
	if rps > 0 {
		base = common.NewRateLimitedTransport(base, rps)
	}

	return &http.Client{Transport: &common.RateLimitLoggingTransport{Base: base, Logger: logger}}
}

const (
	rpcMaxIdleConns        = 16
	rpcIdleConnTimeout     = 30 * time.Second
	rpcTLSHandshakeTimeout = 10 * time.Second
)
