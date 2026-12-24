package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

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
		{call: "getblock", needed: roleIndexer},
		{call: "submitpackage", needed: roleRelayer, err: provider.ErrMethodNotFound},
		{call: "getnetworkinfo", needed: optional, err: provider.ErrMethodNotFound},
	}

	var out bytes.Buffer

	require.True(t, report(&out, results, roleIndexer))
	require.NotContains(t, out.String(), "submitpackage")
	require.Contains(t, out.String(), "no (optional)")

	out.Reset()

	require.False(t, report(&out, results, roleIndexer|roleRelayer))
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
