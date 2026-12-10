package provider_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
)

// scanNode is a node whose scantxoutset "start" runs until the client gives up. It reports the
// "abort" call on aborted, and holds the answer to it until release is closed.
type scanNode struct {
	*httptest.Server

	starts  atomic.Int32
	aborted chan struct{}
	release chan struct{}
}

func newScanNode(t *testing.T, onStart func()) *scanNode {
	t.Helper()

	n := &scanNode{aborted: make(chan struct{}, 4), release: make(chan struct{})}
	n.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage   `json:"id"`
			Params []json.RawMessage `json:"params"`
		}

		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))

		if string(req.Params[0]) == `"abort"` {
			n.aborted <- struct{}{}

			<-n.release

			_, _ = io.WriteString(w, `{"id":`+string(req.ID)+`,"result":true,"error":null}`)

			return
		}

		n.starts.Add(1)

		if onStart != nil {
			onStart()
		}

		<-r.Context().Done() // the scan runs until the client gives up
	}))

	// cleanups run last to first: the held abort answer is released before the server waits
	// for its handlers
	t.Cleanup(n.Close)
	t.Cleanup(func() { close(n.release) })

	return n
}

func (n *scanNode) requireAborted(t *testing.T) {
	t.Helper()

	select {
	case <-n.aborted:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "scantxoutset abort was not sent")
	}
}

func scanClient(t *testing.T, url string, scanTimeout time.Duration) *provider.BitcoindClient {
	t.Helper()

	client, err := provider.NewBitcoindClient(provider.BitcoindConfig{
		Network:     "regtest",
		URL:         url,
		ScanTimeout: scanTimeout,
		// other calls have a far shorter timeout, and a retry would be possible
		Retry: provider.RetryConfig{Timeout: 20 * time.Millisecond, RetryCount: 3, RetryWait: time.Millisecond},
	})
	require.NoError(t, err)

	return client
}

func TestBitcoindScanTimeoutAbortsTheScan(t *testing.T) {
	t.Parallel()

	node := newScanNode(t, nil)

	_, err := scanClient(t, node.URL, 150*time.Millisecond).GetUtxos(context.Background(), "bc1qexample")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NotErrorIs(t, err, provider.ErrScanInProgress)

	node.requireAborted(t)
	require.EqualValues(t, 1, node.starts.Load(), "a timed-out scan is not started again")
}

func TestBitcoindScanCancelAbortsTheScan(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	node := newScanNode(t, cancel) // the caller gives up while the node is scanning

	_, err := scanClient(t, node.URL, time.Minute).GetUtxos(ctx, "bc1qexample")
	require.ErrorIs(t, err, context.Canceled)

	node.requireAborted(t)
}

// The abort runs in the background: GetUtxos returns although the node does not answer it.
func TestBitcoindScanAbortDoesNotBlockTheCaller(t *testing.T) {
	t.Parallel()

	node := newScanNode(t, nil) // holds the answer to the abort until the test ends

	done := make(chan error, 1)

	go func() {
		_, err := scanClient(t, node.URL, 100*time.Millisecond).GetUtxos(context.Background(), "bc1qexample")
		done <- err
	}()

	select {
	case err := <-done:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(3 * time.Second): // the abort has 5s; waiting for it would take longer
		require.FailNow(t, "GetUtxos waited for the abort")
	}

	node.requireAborted(t)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// An attempt that dies before the request is written (held in the rate limiter, the dial, the TLS
// handshake) has started nothing on the node: nothing is aborted there.
func TestBitcoindScanNotSentDoesNotAbort(t *testing.T) {
	t.Parallel()

	var (
		mu       sync.Mutex
		requests []string
	)

	// a transport that never gets as far as writing the request
	hang := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)

		var req struct {
			Params []json.RawMessage `json:"params"`
		}

		_ = json.Unmarshal(body, &req)

		mu.Lock()

		requests = append(requests, string(req.Params[0]))
		mu.Unlock()

		<-r.Context().Done()

		return nil, r.Context().Err()
	})

	client, err := provider.NewBitcoindClient(provider.BitcoindConfig{
		Network:     "regtest",
		URL:         "http://127.0.0.1:1",
		HTTPClient:  &http.Client{Transport: hang},
		ScanTimeout: 100 * time.Millisecond,
		Retry:       provider.RetryConfig{Timeout: time.Second, RetryCount: 1, RetryWait: time.Millisecond},
	})
	require.NoError(t, err)

	_, err = client.GetUtxos(context.Background(), "bc1qexample")
	require.Error(t, err)

	// an abort, if one were sent, would be on its way in the background: give it ample time
	time.Sleep(500 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()

	require.Equal(t, []string{`"start"`}, requests, "no abort for a scan that was never sent")
}

func TestBitcoindScanUsesItsOwnTimeout(t *testing.T) {
	t.Parallel()

	// An answer slower than the per-attempt timeout of other calls, within the scan timeout.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := requestID(t, r)

		time.Sleep(500 * time.Millisecond)

		_, _ = io.WriteString(w, `{"id":`+id+`,"result":{"success":true,"unspents":[]},"error":null}`)
	}))
	t.Cleanup(srv.Close)

	client, err := provider.NewBitcoindClient(provider.BitcoindConfig{
		Network:     "regtest",
		URL:         srv.URL,
		ScanTimeout: 10 * time.Second,
		Retry:       provider.RetryConfig{Timeout: 100 * time.Millisecond, RetryCount: 1, RetryWait: time.Millisecond},
	})
	require.NoError(t, err)

	utxos, err := client.GetUtxos(context.Background(), "bc1qexample")
	require.NoError(t, err)
	require.Empty(t, utxos)

	_, err = client.GetBestBlockHash(context.Background()) // a normal call still has the short timeout
	require.Error(t, err)
}
