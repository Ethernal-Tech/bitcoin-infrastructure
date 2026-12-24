package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
)

func writeConfig(t *testing.T, cfg map[string]any) string {
	t.Helper()

	raw, err := json.Marshal(cfg)
	require.NoError(t, err)

	path := filepath.Join(t.TempDir(), "node.json")
	require.NoError(t, os.WriteFile(path, raw, 0o600))

	return path
}

func TestReportByRole(t *testing.T) {
	results := []result{
		{call: "getblock", needed: roleValidator},
		{call: "submitpackage", needed: roleRelayer, err: provider.ErrMethodNotFound},
		{call: "getnetworkinfo", needed: optional, err: provider.ErrMethodNotFound},
	}

	var out bytes.Buffer

	require.True(t, report(&out, results, roleValidator))
	require.NotContains(t, out.String(), "submitpackage")
	require.Contains(t, out.String(), "no (optional)")

	out.Reset()

	require.False(t, report(&out, results, roleValidator|roleRelayer))
	require.Contains(t, out.String(), "NOT usable, failed or not checked: submitpackage")

	// a skipped check is not a passed one
	require.False(t, report(&out, []result{{call: "scantxoutset", needed: roleRelayer, err: errSkipped}}, roleRelayer))
}

func TestRefusedForInputs(t *testing.T) {
	_, err := refusedForInputs(provider.MempoolAcceptResult{RejectReason: "missing-inputs"}.Err())
	require.NoError(t, err)

	// what Core before 28 says to a version 3 transaction
	_, err = refusedForInputs(provider.MempoolAcceptResult{RejectReason: "version"}.Err())
	require.ErrorIs(t, err, provider.ErrRejected)

	_, err = refusedForInputs(nil)
	require.ErrorIs(t, err, errWrongNode)
}

func TestPrintable(t *testing.T) {
	require.Equal(t, "/Satoshi:30.1.0/ [2J", printable("/Satoshi:30.1.0/\x1b[2J"))
}

// An endpoint that refuses everything fails every call, and its API key stays out of the output.
func TestRunRefusedCallsAndSecretURL(t *testing.T) {
	const key = "s3cr3t-api-key"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no access to "+r.URL.String(), http.StatusForbidden)
	}))
	defer server.Close()

	path := writeConfig(t, map[string]any{"url": server.URL + "/" + key, "network": "testnet4"})

	var out bytes.Buffer

	err := run(t.Context(), []string{"-config", path}, &out)
	require.ErrorIs(t, err, errNotUsable)
	require.NotContains(t, out.String()+err.Error(), key)
	require.Contains(t, out.String(), "403")
	require.NotContains(t, out.String(), " ok ")
}

// What a node says about an unknown transaction tells if its index is finished, also when a secret of
// the URL is a part of that text and is scrubbed from the error.
func TestTxIndexProbe(t *testing.T) {
	for name, tc := range map[string]struct {
		message string
		wantErr error
	}{
		"finished": {message: "No such mempool or blockchain transaction. Use gettransaction for wallet transactions."},
		"still building": {
			message: "No such mempool transaction. Blockchain transactions are still in the process of being indexed",
			wantErr: provider.ErrTxIndexRequired,
		},
		"no index": {
			message: "No such mempool transaction. Use -txindex or provide a block hash",
			wantErr: provider.ErrTxIndexRequired,
		},
	} {
		for _, path := range []string{"", "/chain", "/index", "/process"} {
			t.Run(name+path, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var req struct {
						ID json.RawMessage `json:"id"`
					}

					_ = json.NewDecoder(r.Body).Decode(&req)

					w.WriteHeader(http.StatusInternalServerError)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"id": req.ID, "error": map[string]any{"code": -5, "message": tc.message},
					})
				}))
				defer server.Close()

				client, err := provider.NewBitcoindClient(provider.BitcoindConfig{
					URL: server.URL + path, Network: "regtest", Retry: provider.RetryConfig{RetryCount: 1},
				})
				require.NoError(t, err)

				c := &checker{client: client}
				c.checkMempool(t.Context())

				for _, r := range c.results {
					if r.call == "getrawtransaction (txindex)" {
						require.ErrorIs(t, r.err, tc.wantErr)

						return
					}
				}

				t.Fatal("the index was not checked")
			})
		}
	}
}

// A reason inside a result is not an error of the client, so the client has not scrubbed it.
func TestRunSecretInResult(t *testing.T) {
	const key = "s3cr3t-api-key"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params [][]string      `json:"params"`
		}

		_ = json.NewDecoder(r.Body).Decode(&req)

		result := any(map[string]any{"version": 1, "subversion": r.URL.Path})

		if req.Method == "testmempoolaccept" {
			raw, _ := hex.DecodeString(req.Params[0][0])

			var tx wire.MsgTx

			_ = tx.Deserialize(bytes.NewReader(raw))
			result = []any{map[string]any{"txid": tx.TxID(), "allowed": false, "reject-reason": "ask " + r.URL.Path}}
		}

		_ = json.NewEncoder(w).Encode(map[string]any{"id": req.ID, "result": result})
	}))
	defer server.Close()

	path := writeConfig(t, map[string]any{"url": server.URL + "/" + key, "network": "testnet4"})

	var out bytes.Buffer

	require.ErrorIs(t, run(t.Context(), []string{"-config", path}, &out), errNotUsable)
	require.Contains(t, out.String(), "transaction rejected: ask /[redacted]")
	require.NotContains(t, out.String(), key)
}

func TestRunArguments(t *testing.T) {
	path := writeConfig(t, map[string]any{"url": "http://127.0.0.1:1", "network": "regtest"})

	for _, args := range [][]string{
		{"-config", path, "-role", "batcher"},
		{"-config", path, "-blocks", "0"},
		{"-config", path, "-start-height", "-1"},
		{"-config", path, "extra"},
		{"-config", filepath.Join(t.TempDir(), "none.json")},
	} {
		err := run(t.Context(), args, &bytes.Buffer{})
		require.Error(t, err, args)
		require.False(t, errors.Is(err, errNotUsable), args)
	}
}
