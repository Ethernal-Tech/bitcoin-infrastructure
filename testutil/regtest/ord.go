package regtest

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const ordTimeout = 5 * time.Minute

// Ord runs a command of ord, the reference indexer of the Runes protocol, on the chain of the node and
// decodes its JSON output into out. dataDir keeps the index of ord between calls. The binary is
// ORD_BINARY; Ord returns false without running anything when that is not set.
func (n *Node) Ord(t *testing.T, dataDir string, out any, command string) bool {
	t.Helper()

	binary := os.Getenv("ORD_BINARY")
	if binary == "" {
		return false
	}

	ctx, cancel := context.WithTimeout(t.Context(), ordTimeout)
	defer cancel()

	var stderr bytes.Buffer

	//nolint:gosec // the binary is chosen by whoever runs the tests
	cmd := exec.CommandContext(ctx, binary, "--regtest", "--index-runes", "--no-index-inscriptions",
		"--data-dir", dataDir, "--bitcoin-rpc-url", n.RPCURL, "--bitcoin-rpc-username", n.RPCUser,
		"--bitcoin-rpc-password", n.RPCPassword, command)
	cmd.Stderr = &stderr

	data, err := cmd.Output()
	require.NoError(t, err, "ord %s: %s", command, stderr.String())
	require.NoError(t, json.Unmarshal(data, out))

	return true
}

// OrdBalances is the output of the ord command "balances": rune name, outpoint, amount.
type OrdBalances struct {
	Runes map[string]map[string]struct {
		Amount json.Number `json:"amount"`
	} `json:"runes"`
}

// OrdRunes is the output of the ord command "runes", by rune name.
type OrdRunes struct {
	Runes map[string]struct {
		ID     string      `json:"id"`
		Burned json.Number `json:"burned"`
		Mints  json.Number `json:"mints"`
	} `json:"runes"`
}
