package provider

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"
)

// Sentinel errors both backends return, wrapped with the backend's message; test them with
// errors.Is.
var (
	// ErrAlreadyInChain means the transaction (or its outputs) is already in a block. bitcoind
	// says "Transaction already in block chain" or "Transaction outputs already in utxo set".
	ErrAlreadyInChain = errors.New("transaction already in block chain")
	// ErrAlreadyKnown means the node already has the transaction in its mempool. bitcoind says
	// "txn-already-known" or "txn-already-in-mempool".
	ErrAlreadyKnown = errors.New("transaction already known")
	// ErrMissingInputs means the transaction spends an output that does not exist or is already
	// spent ("bad-txns-inputs-missingorspent"; "missing-inputs" in testmempoolaccept).
	ErrMissingInputs = errors.New("transaction inputs missing or spent")
	// ErrNotFound means the transaction, block or mempool entry does not exist.
	ErrNotFound = errors.New("not found")
	// ErrNoFeeEstimate means the backend has no fee estimate for the request, which is normal
	// on a node that has just started or on regtest.
	ErrNoFeeEstimate = errors.New("no fee estimate available")
	// ErrRejected means the node refused a transaction for a policy or consensus reason that has
	// no sentinel of its own (testmempoolaccept and submitpackage report these as text).
	ErrRejected = errors.New("transaction rejected")
	// ErrPackageRejected means submitpackage did not accept every transaction of the package.
	ErrPackageRejected = errors.New("package rejected")
	// ErrPrevoutsUnavailable means a block came back without the prevouts of its inputs, which
	// bitcoind leaves out when it has no undo data for the block (a pruned block). The indexer
	// must not use such a block.
	ErrPrevoutsUnavailable = errors.New("block prevouts unavailable")
	// ErrNotOnBestChain means the block exists but is not on the node's best chain any more
	// (a stale block after a reorg).
	ErrNotOnBestChain = errors.New("block is not on the best chain")
	// ErrTxIndexRequired means the node cannot look up a confirmed transaction by txid because
	// it runs without -txindex or still builds that index; run bitcoind with -txindex=1 for GetTx and GetTxStatus.
	ErrTxIndexRequired = errors.New("node needs -txindex to look up confirmed transactions")
	// ErrInvalidResponse means the backend answered with data that is inconsistent or out of
	// range: a block that does not hash to its id, a transaction that is not the one asked
	// for, an amount above the Bitcoin supply, a fee rate above the configured cap.
	ErrInvalidResponse = errors.New("invalid response")
	// ErrInvalidWitnessCommitment means the witness data of a block does not match the commitment in
	// its coinbase, or a block with witness data has none (BIP141). It wraps ErrInvalidResponse.
	ErrInvalidWitnessCommitment = fmt.Errorf("%w: witness commitment", ErrInvalidResponse)
	// ErrMethodNotFound means the endpoint does not offer the RPC method, as with hosted
	// providers that leave out submitpackage or verbosity-3 blocks.
	ErrMethodNotFound = errors.New("rpc method not found")
	// ErrScanInProgress means bitcoind is busy with another scantxoutset call, which it runs
	// one at a time. It is retried.
	ErrScanInProgress = errors.New("scantxoutset already in progress")
	// ErrNodeWarmingUp means bitcoind is still starting. It is retried.
	ErrNodeWarmingUp = errors.New("node is warming up")
	// ErrInvalidArgument means the caller passed arguments the call cannot use, such as the same
	// transaction twice; no request was made.
	ErrInvalidArgument = errors.New("invalid argument")
	// ErrInvalidConfig means a backend configuration is unusable.
	ErrInvalidConfig = errors.New("invalid provider config")
)

// mapRejection returns the sentinel that matches a node's rejection message, or nil. Both
// bitcoind and Esplora-style servers quote bitcoind's reasons, so one mapping serves both.
func mapRejection(message string) error {
	msg := strings.ToLower(message)

	switch {
	case strings.Contains(msg, "already in block chain"),
		strings.Contains(msg, "already in utxo set"):
		return ErrAlreadyInChain
	case strings.Contains(msg, "txn-already-known"),
		strings.Contains(msg, "txn-already-in-mempool"):
		return ErrAlreadyKnown
	case strings.Contains(msg, "bad-txns-inputs-missingorspent"),
		strings.Contains(msg, "missing-inputs"), // testmempoolaccept and submitpackage
		strings.Contains(msg, "missing inputs"):
		return ErrMissingInputs
	default:
		return nil
	}
}

// bitcoind RPC error codes the client interprets (src/rpc/protocol.h).
const (
	rpcCodeMethodNotFound      = -32601
	rpcCodeInvalidAddressOrKey = -5
	rpcCodeInvalidParameter    = -8
	rpcCodeAlreadyInChain      = -27
	rpcCodeInWarmup            = -28
)

// RPCError is an error object a JSON-RPC endpoint returned for a call. When the error is one
// the package recognises it unwraps to the matching sentinel (ErrAlreadyKnown, ...).
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`

	method string
	kind   error
	// needsTxIndex is set from the raw message by classify, before any scrubbing.
	needsTxIndex bool
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("%s: rpc error %d: %s", e.method, e.Code, e.Message)
}

// Unwrap returns the sentinel for the error, or nil when it is not a recognised one.
func (e *RPCError) Unwrap() error {
	return e.kind
}

// classify sets the sentinel the error unwraps to.
func (e *RPCError) classify() {
	e.needsTxIndex = e.Code == rpcCodeInvalidAddressOrKey && (strings.Contains(e.Message, "-txindex") ||
		strings.Contains(e.Message, "in the process of being indexed"))

	switch {
	case e.Code == rpcCodeAlreadyInChain:
		e.kind = ErrAlreadyInChain
	case e.Code == rpcCodeInWarmup:
		e.kind = ErrNodeWarmingUp
	case e.Code == rpcCodeMethodNotFound:
		e.kind = ErrMethodNotFound
	case e.Code == rpcCodeInvalidParameter && strings.Contains(strings.ToLower(e.Message), "scan already in progress"):
		e.kind = ErrScanInProgress
	default:
		e.kind = mapRejection(e.Message)
	}
}

// txIndexRequired maps bitcoind's "-5 ... Use -txindex or provide a block hash" answer, which
// getrawtransaction gives for a transaction that is not in the mempool when the node has no
// transaction index, to ErrTxIndexRequired and returns every other error as it is.
func txIndexRequired(err error) error {
	var rpcErr *RPCError
	if errors.As(err, &rpcErr) && rpcErr.needsTxIndex {
		return fmt.Errorf("%w: %w", ErrTxIndexRequired, err)
	}

	return err
}

// notFoundOnCode maps an RPC error with one of the codes to ErrNotFound and returns every other
// error as it is. bitcoind uses -5 for "no such transaction/block" but also for malformed keys
// and descriptors, so each method names the codes that mean "not found" for it.
func notFoundOnCode(err error, codes ...int) error {
	var rpcErr *RPCError
	if !errors.As(err, &rpcErr) {
		return err
	}

	for _, code := range codes {
		if rpcErr.Code == code {
			return fmt.Errorf("%w: %w", ErrNotFound, err)
		}
	}

	return err
}

// HTTPStatusError is the error for an HTTP response with a status the client cannot use. Its
// body is cut to a short prefix.
type HTTPStatusError struct {
	StatusCode int
	Body       string
	// Rejection is the sentinel for a broadcast rejection quoted in the body, or nil. Only the
	// Esplora client sets it; the bitcoind client always leaves it nil and reports node
	// rejections as *RPCError, from a JSON-RPC error with the request id.
	Rejection error
}

func (e *HTTPStatusError) Error() string {
	if e.Body == "" {
		if e.Rejection != nil {
			// Body withheld (endpoint URL or credentials are secret): only the sentinel is shown.
			return fmt.Sprintf("http status %d: %s", e.StatusCode, e.Rejection)
		}

		return fmt.Sprintf("http status %d", e.StatusCode)
	}

	return fmt.Sprintf("http status %d: %s", e.StatusCode, e.Body)
}

// Unwrap returns the sentinel for the rejection quoted in the body, or nil.
func (e *HTTPStatusError) Unwrap() error {
	return e.Rejection
}

const maxErrorBody = 512

// decodeError describes a failed JSON decode without the offending value or field:
// encoding/json quotes the value of a field of the wrong type ("cannot unmarshal string
// \"...\""), its field path includes the keys of response maps, and a proxy may answer with a
// page that holds the request URL. Only the Go type wanted is named.
func decodeError(err error) error {
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		return fmt.Errorf("%w: a JSON value has the wrong type, want %s", ErrInvalidResponse, typeErr.Type)
	}

	return stripRequestURL(err)
}

// newHTTPStatusError builds the error for a response. The rejection is classified from the raw
// body first. With redact set (the endpoint URL holds a secret, see urlHasSecret, or the request
// carries credentials) the body text is dropped: a proxy may echo the request path, query or
// credentials, and with them the key or password, in its error page.
func newHTTPStatusError(status int, body []byte, redact bool) *HTTPStatusError {
	// The excerpt was read up to maxErrorBody bytes and may stop inside a character.
	text := strings.TrimSpace(dropPartialRune(string(body)))
	rejection := mapRejection(text)

	if redact {
		return &HTTPStatusError{StatusCode: status, Rejection: rejection}
	}

	return &HTTPStatusError{StatusCode: status, Body: cutText(text), Rejection: rejection}
}

// cutText cuts text to maxErrorBody bytes, on a rune boundary, and marks the cut with "...".
// Only the rune split by the cut is dropped; the text before it is left as it is.
func cutText(text string) string {
	if len(text) <= maxErrorBody {
		return text
	}

	cut := maxErrorBody
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}

	return text[:cut] + "..."
}

// retryableStatus reports whether a server may answer differently on the next attempt.
func retryableStatus(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError,
		http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

// stripRequestURL removes the request URL from a transport error. Hosted providers often carry
// an API key in the URL, and net/http repeats the URL in its errors.
func stripRequestURL(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return fmt.Errorf("%s: %w", urlErr.Op, urlErr.Err)
	}

	return err
}

// dropPartialRune removes an incomplete UTF-8 sequence at the end of text, left by a read that
// stopped inside a character. Other bytes are left as they are.
func dropPartialRune(text string) string {
	for i := 1; i <= utf8.UTFMax && i <= len(text); i++ {
		if utf8.RuneStart(text[len(text)-i]) {
			if !utf8.FullRuneInString(text[len(text)-i:]) {
				return text[:len(text)-i]
			}

			return text
		}
	}

	return text
}
