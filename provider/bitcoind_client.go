package provider

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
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
	// endpoint is the parsed URL, for scrubbing its secret fragments from RPC error messages.
	endpoint *url.URL
	// redactBodies is set when the URL holds a secret or credentials are set: HTTP error bodies
	// of the endpoint, which may echo the URL or the credentials, are not kept.
	redactBodies bool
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

	// Ids start at a random value, so a response misrouted from another client or an earlier
	// process does not carry the id of this one's request by chance.
	client.nextID.Store(randomIDSeed())

	// validate has parsed the URL already
	client.endpoint, _ = url.Parse(cfg.URL)
	client.redactBodies = urlHasSecret(client.endpoint) || cfg.hasCredentials()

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

// randomIDSeed returns a random start for the request ids below 2^52, so ids stay exact in a
// proxy that reads JSON numbers as float64 (JavaScript).
func randomIDSeed() uint64 {
	var b [8]byte

	_, _ = rand.Read(b[:]) // never fails since Go 1.24

	return binary.BigEndian.Uint64(b[:]) >> 12
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      uint64 `json:"id"`
	Method  string `json:"method"`
	Params  []any  `json:"params"`
}

type rpcResponse struct {
	// ID is the echoed request id; checkResponseID compares it with the one sent.
	ID json.RawMessage `json:"id"`
	// Result is the caller's output value; the decoder writes the result straight into it.
	Result any       `json:"result"`
	Error  *RPCError `json:"error"`
}

// checkResponseID fails when the id of a response is not the id of its request, so a stale,
// cached or misrouted response (a hosted proxy) is not taken as another call's answer. With
// idOptional (an error the caller does not take as success) a null or missing id passes, which
// JSON-RPC allows when the server could not read the request; such an error is taken as the
// node's, so a proxy page in the {"error":{"code","message"}} shape is returned as an RPCError,
// not as its HTTP status. A different id is always refused.
func checkResponseID(raw json.RawMessage, want uint64, idOptional bool) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		if idOptional {
			return nil
		}

		return fmt.Errorf("%w: response has no id", ErrInvalidResponse)
	}

	var got uint64
	if err := json.Unmarshal(trimmed, &got); err != nil || got != want {
		return fmt.Errorf("%w: response id does not match the request", ErrInvalidResponse)
	}

	return nil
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
	id := c.nextID.Add(1)

	body, err := json.Marshal(rpcRequest{JSONRPC: "1.0", ID: id, Method: method, Params: params})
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

		// Broadcast takes these two as success, so they need the id like a result does.
		countsAsSuccess := errors.Is(decoded.Error, ErrAlreadyKnown) || errors.Is(decoded.Error, ErrAlreadyInChain)

		if err := checkResponseID(decoded.ID, id, !countsAsSuccess); err != nil {
			return fmt.Errorf("%s: %w", method, err)
		}

		// The credentials of this request, not of the config: a cookie changes when the node
		// restarts.
		var secrets []string
		if ok {
			secrets = credentialSecrets(user, password)
		}

		if scrubber := newScrubber(c.endpoint, secrets...); scrubber != nil {
			decoded.Error.Message = scrubber.Replace(decoded.Error.Message)
		}

		return decoded.Error
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("%s: %w", method, newHTTPStatusError(resp.StatusCode, head.buf, c.redactBodies))
	}

	// Only a 200 answer is held to its id: a proxy's own JSON error page (a 429) has none and
	// keeps its status error above.
	if err := checkResponseID(decoded.ID, id, false); err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}

	if out != nil {
		reflect.ValueOf(out).Elem().Set(fresh.Elem())
	}

	return nil
}
