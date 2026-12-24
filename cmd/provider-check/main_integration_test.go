//go:build integration

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/testutil/regtest"
)

func nodeConfig(t *testing.T, node *regtest.Node) map[string]any {
	t.Helper()

	return map[string]any{
		"url": node.RPCURL, "user": node.RPCUser, "password": node.RPCPassword, "network": "regtest",
	}
}

func TestIntegrationProviderCheck(t *testing.T) {
	t.Parallel()

	node := regtest.StartLocal(t)
	node.Mine(t, 30)

	cfg := nodeConfig(t, node)

	var out bytes.Buffer

	// an empty mempool, then one with a transaction
	require.NoError(t, run(t.Context(), []string{"-config", writeConfig(t, cfg)}, &out), out.String())
	node.Send(t, node.NewAddress(t), 100_000)
	require.NoError(t, run(t.Context(), []string{"-config", writeConfig(t, cfg)}, &out), out.String())
	require.NotContains(t, out.String(), "FAIL")
	require.NotContains(t, out.String(), "optional")

	t.Log(out.String())

	// nothing but that transaction is in the mempool: the probes were not taken
	var mempool []string

	node.Call(t, "getrawmempool", &mempool)
	require.Len(t, mempool, 1)

	out.Reset()

	cfg["network"] = "testnet4"

	require.ErrorIs(t, run(t.Context(), []string{"-config", writeConfig(t, cfg)}, &out), errNotUsable)
	require.Contains(t, out.String(), "its genesis block is not that of testnet4")
}

// prunedProxy forwards to the node, but answers for the blocks below height like a pruned node does.
func prunedProxy(t *testing.T, node *regtest.Node, height int) string {
	t.Helper()

	pruned := map[string]bool{}

	for h := range height {
		var hash string

		node.Call(t, "getblockhash", &hash, h)
		pruned[hash] = true
	}

	target, err := url.Parse(node.RPCURL)
	require.NoError(t, err)

	proxy := httputil.NewSingleHostReverseProxy(target)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)

		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params []any           `json:"params"`
		}

		_ = json.Unmarshal(body, &req)

		if req.Method == "getblock" {
			if hash, _ := req.Params[0].(string); pruned[hash] {
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprintf(w, `{"result":null,"error":{"code":-1,"message":"Block not available (pruned data)"},"id":%s}`, req.ID)

				return
			}
		}

		r.Body = io.NopCloser(bytes.NewReader(body))
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)

	return server.URL
}

// A pruned node without txindex serves an indexer that starts late enough, but not the relayer.
func TestIntegrationProviderCheckPrunedNode(t *testing.T) {
	t.Parallel()

	node := regtest.StartLocal(t, "-txindex=0")
	node.Mine(t, 40)

	cfg := nodeConfig(t, node)
	cfg["url"] = prunedProxy(t, node, 17)
	path := writeConfig(t, cfg)

	var out bytes.Buffer

	require.ErrorIs(t, run(t.Context(), []string{"-config", path, "-role", "validator"}, &out), errNotUsable)
	require.Contains(t, out.String(), "blocks from about 17 on")
	require.NoError(t, run(t.Context(), []string{"-config", path, "-role", "validator", "-start-height", "17", "-blocks", "1000"}, &out),
		out.String())

	out.Reset()

	require.ErrorIs(t, run(t.Context(), []string{"-config", path, "-role", "relayer"}, &out), errNotUsable)
	require.Contains(t, out.String(), "failed or not checked: getrawtransaction (txindex)\n")
}

// The relayer does not read blocks, so an endpoint that refuses them can still serve it.
func TestIntegrationProviderCheckRelayerWithoutBlocks(t *testing.T) {
	t.Parallel()

	node := regtest.StartLocal(t)
	node.Mine(t, 5)

	cfg := nodeConfig(t, node)
	cfg["url"] = prunedProxy(t, node, 6)

	var out bytes.Buffer

	require.NoError(t, run(t.Context(), []string{"-config", writeConfig(t, cfg), "-role", "relayer"}, &out), out.String())
	require.Contains(t, out.String(), "has the index, not tried with a transaction")
}

func TestIntegrationProviderCheckOtherPolicy(t *testing.T) {
	t.Parallel()

	// a data carrier limit of 0 bytes refuses the batch tag, as a node with its own policy would
	node := regtest.StartLocal(t, "-datacarrier=0")
	node.Mine(t, 5)

	var out bytes.Buffer

	require.ErrorIs(t, run(t.Context(), []string{"-config", writeConfig(t, nodeConfig(t, node))}, &out), errNotUsable)
	require.Contains(t, out.String(), "testmempoolaccept (TRUC, P2A), testmempoolaccept (package), submitpackage")

	t.Log(out.String())
}
