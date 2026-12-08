package regtest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

// Client is a minimal bitcoind JSON-RPC client for tests. It speaks JSON-RPC 1.0 over HTTP
// basic auth, the dialect every bitcoind version accepts.
type Client struct {
	url      string
	user     string
	password string
	http     *http.Client
	nextID   *atomic.Uint64
}

// NewClient returns a client for the bitcoind RPC endpoint at rawURL.
func NewClient(rawURL, user, password string) *Client {
	return &Client{
		url:      strings.TrimRight(rawURL, "/"),
		user:     user,
		password: password,
		http:     &http.Client{Timeout: 60 * time.Second},
		nextID:   &atomic.Uint64{},
	}
}

// WithWallet returns a client whose calls go to the named wallet (the /wallet/<name> endpoint).
func (c *Client) WithWallet(name string) *Client {
	walletClient := *c
	walletClient.url = c.url + "/wallet/" + url.PathEscape(name)

	return &walletClient
}

// RPCError is an error bitcoind returned for a call, such as -8 (invalid parameter) or
// -28 (still warming up).
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("bitcoind rpc error %d: %s", e.Code, e.Message)
}

// RPCErrorCodeInWarmup is the error code bitcoind returns while it is still loading.
const RPCErrorCodeInWarmup = -28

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

// Call runs method with params and decodes the result into out (skipped when out is nil).
func (c *Client) Call(ctx context.Context, method string, out any, params ...any) error {
	if params == nil {
		params = []any{}
	}

	body, err := json.Marshal(rpcRequest{JSONRPC: "1.0", ID: c.nextID.Add(1), Method: method, Params: params})
	if err != nil {
		return fmt.Errorf("%s: encode request: %w", method, err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}

	req.SetBasicAuth(c.user, c.password)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return fmt.Errorf("%s: read response: %w", method, err)
	}

	// bitcoind answers RPC errors with HTTP 404 or 500 and a JSON body, so the body decides.
	var decoded rpcResponse
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return fmt.Errorf("%s: http status %d: %s", method, resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	if decoded.Error != nil {
		return fmt.Errorf("%s: %w", method, decoded.Error)
	}

	if out == nil {
		return nil
	}

	if err := json.Unmarshal(decoded.Result, out); err != nil {
		return fmt.Errorf("%s: decode result: %w", method, err)
	}

	return nil
}

// IsRPCError reports whether err carries the bitcoind error code.
func IsRPCError(err error, code int) bool {
	var rpcErr *RPCError

	return errors.As(err, &rpcErr) && rpcErr.Code == code
}
