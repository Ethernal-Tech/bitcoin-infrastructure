// Package regtest runs Bitcoin Core in regtest mode for integration tests: it starts and stops
// a node (or attaches to one already running), mines blocks and funds addresses.
//
// Start attaches to the node in BITCOIN_REGTEST_RPC_URL when it is set (CI starts one shared
// node) and otherwise launches a private bitcoind from BITCOIND_BINARY or PATH. Every Node uses
// its own wallet, so tests sharing a node do not spend each other's coins.
package regtest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	// EnvRPCURL, when set, makes Start attach to that regtest node instead of launching one.
	EnvRPCURL = "BITCOIN_REGTEST_RPC_URL"
	// EnvRPCUser is the RPC user of the node in EnvRPCURL.
	EnvRPCUser = "BITCOIN_REGTEST_RPC_USER"
	// EnvRPCPassword is the RPC password of the node in EnvRPCURL.
	EnvRPCPassword = "BITCOIN_REGTEST_RPC_PASSWORD" //nolint:gosec // the name of a variable, not a secret
	// EnvBitcoind is the bitcoind binary StartLocal runs. PATH is searched when it is unset.
	EnvBitcoind = "BITCOIND_BINARY"

	// CoinbaseMaturity is how many confirmations a coinbase output needs before it can be spent.
	CoinbaseMaturity = 100

	startAttempts = 3
	readyTimeout  = 60 * time.Second
	stopTimeout   = 30 * time.Second
	callTimeout   = 60 * time.Second
)

// Node is a regtest bitcoind used by one test, with a wallet of its own.
type Node struct {
	RPCURL      string
	RPCUser     string
	RPCPassword string
	// WalletName is the wallet this Node mines to and funds from.
	WalletName string
	// DataDir is the node's data directory; empty when the node was attached, not launched.
	DataDir string

	client       *Client
	wallet       *Client
	minerAddress string

	cmd      *exec.Cmd
	exited   chan struct{}
	exitErr  error
	stopOnce sync.Once
	stopErr  error
}

// Start attaches to the node in BITCOIN_REGTEST_RPC_URL when it is set, otherwise launches a
// private node with StartLocal. The test fails if neither works.
func Start(tb testing.TB) *Node {
	tb.Helper()

	if rpcURL := os.Getenv(EnvRPCURL); rpcURL != "" {
		return Attach(tb, rpcURL, os.Getenv(EnvRPCUser), os.Getenv(EnvRPCPassword))
	}

	return StartLocal(tb)
}

// Attach uses a running regtest node and creates a wallet for this test on it. The node is
// left running when the test ends. The test fails if the node is not on regtest.
func Attach(tb testing.TB, rpcURL, user, password string) *Node {
	tb.Helper()

	n := &Node{RPCURL: rpcURL, RPCUser: user, RPCPassword: password, client: NewClient(rpcURL, user, password)}

	n.requireRegtest(tb)
	n.createWallet(tb)

	return n
}

// StartLocal launches a private bitcoind -regtest in a temporary data directory, waits until its
// RPC answers and creates a wallet. The node is stopped when the test ends.
func StartLocal(tb testing.TB) *Node {
	tb.Helper()

	binary := os.Getenv(EnvBitcoind)
	if binary == "" {
		path, err := exec.LookPath("bitcoind")
		require.NoError(tb, err,
			"bitcoind not found: set %s or add it to PATH (make install-bitcoind)", EnvBitcoind)

		binary = path
	}

	var lastErr error

	// The RPC port is picked free but may be taken before bitcoind binds it, so retry.
	for range startAttempts {
		n, err := launch(tb, binary)
		if err == nil {
			tb.Cleanup(func() {
				if err := n.Stop(); err != nil {
					tb.Errorf("stop regtest node: %v", err)
				}
			})

			n.requireRegtest(tb)
			n.createWallet(tb)

			return n
		}

		lastErr = err
	}

	require.NoError(tb, lastErr, "start bitcoind -regtest")

	return nil
}

func launch(tb testing.TB, binary string) (*Node, error) {
	tb.Helper()

	port, err := freePort()
	if err != nil {
		return nil, err
	}

	dataDir := tb.TempDir()
	password := randomHex(16)
	n := &Node{
		RPCURL:      "http://127.0.0.1:" + strconv.Itoa(port),
		RPCUser:     "regtest",
		RPCPassword: password,
		DataDir:     dataDir,
		exited:      make(chan struct{}),
	}
	n.client = NewClient(n.RPCURL, n.RPCUser, n.RPCPassword)

	// Strict relay policy: regtest accepts non-standard transactions by default, so turn that
	// off to make what passes here what a mainnet or testnet4 node would relay.
	//nolint:gosec // the binary comes from the test environment
	n.cmd = exec.Command(binary,
		"-regtest",
		"-server",
		"-datadir="+dataDir,
		"-rpcbind=127.0.0.1",
		"-rpcallowip=127.0.0.1",
		"-rpcport="+strconv.Itoa(port),
		"-rpcuser="+n.RPCUser,
		"-rpcpassword="+password,
		"-listen=0",
		"-fallbackfee=0.0002",
		"-acceptnonstdtxn=0",
		"-printtoconsole=0",
	)

	if err := n.cmd.Start(); err != nil {
		return nil, fmt.Errorf("run %s: %w", binary, err)
	}

	go func() {
		n.exitErr = n.cmd.Wait()
		close(n.exited)
	}()

	if err := n.waitReady(); err != nil {
		_ = n.kill()

		return nil, err
	}

	return n, nil
}

// waitReady polls the RPC until it answers or the process exits.
func (n *Node) waitReady() error {
	deadline := time.Now().UTC().Add(readyTimeout)

	for {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		err := n.client.Call(ctx, "getblockchaininfo", nil)

		cancel()

		if err == nil {
			return nil
		}

		select {
		case <-n.exited:
			return fmt.Errorf("bitcoind exited during startup (%w): %s", n.exitErr, n.debugLogTail())
		case <-time.After(100 * time.Millisecond):
		}

		if time.Now().UTC().After(deadline) {
			return fmt.Errorf("bitcoind RPC not ready after %v: %w", readyTimeout, err)
		}
	}
}

// Stop shuts a launched node down through RPC and waits for the process to exit, killing it
// after 30s. It is a no-op for an attached node and safe to call more than once.
func (n *Node) Stop() error {
	if n.cmd == nil {
		return nil
	}

	n.stopOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		if err := n.client.Call(ctx, "stop", nil); err != nil {
			n.stopErr = errors.Join(fmt.Errorf("rpc stop: %w", err), n.kill())

			return
		}

		select {
		case <-n.exited:
		case <-time.After(stopTimeout):
			n.stopErr = errors.Join(fmt.Errorf("bitcoind did not exit within %v", stopTimeout), n.kill())
		}
	})

	return n.stopErr
}

func (n *Node) kill() error {
	if err := n.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}

	<-n.exited

	return nil
}

// Client returns the node-level RPC client (no wallet).
func (n *Node) Client() *Client {
	return n.client
}

// Wallet returns the RPC client of this Node's wallet.
func (n *Node) Wallet() *Client {
	return n.wallet
}

// Call runs a node-level RPC method and decodes its result into out, failing the test on error.
func (n *Node) Call(tb testing.TB, method string, out any, params ...any) {
	tb.Helper()

	ctx, cancel := context.WithTimeout(tb.Context(), callTimeout)
	defer cancel()

	require.NoError(tb, n.client.Call(ctx, method, out, params...))
}

// WalletCall runs an RPC method on this Node's wallet and decodes its result into out, failing
// the test on error.
func (n *Node) WalletCall(tb testing.TB, method string, out any, params ...any) {
	tb.Helper()

	ctx, cancel := context.WithTimeout(tb.Context(), callTimeout)
	defer cancel()

	require.NoError(tb, n.wallet.Call(ctx, method, out, params...))
}

// BlockCount returns the height of the node's best block.
func (n *Node) BlockCount(tb testing.TB) int64 {
	tb.Helper()

	var height int64

	n.Call(tb, "getblockcount", &height)

	return height
}

// NewAddress returns a new bech32m (P2TR) address of this Node's wallet.
func (n *Node) NewAddress(tb testing.TB) string {
	tb.Helper()

	var address string

	n.WalletCall(tb, "getnewaddress", &address, "", "bech32m")

	return address
}

// Mine mines blocks to this Node's wallet and returns their hashes.
func (n *Node) Mine(tb testing.TB, blocks int) []string {
	tb.Helper()

	return n.MineTo(tb, n.minerAddress, blocks)
}

// MineTo mines blocks paying the coinbase to address and returns their hashes.
func (n *Node) MineTo(tb testing.TB, address string, blocks int) []string {
	tb.Helper()

	var hashes []string

	n.Call(tb, "generatetoaddress", &hashes, blocks, address)
	require.Len(tb, hashes, blocks)

	return hashes
}

// Send pays sats to address from this Node's wallet without confirming it, mining mature
// coins first when the wallet cannot cover the amount. It returns the txid.
func (n *Node) Send(tb testing.TB, address string, sats int64) string {
	tb.Helper()

	require.Positive(tb, sats, "amount must be positive")
	n.ensureSpendable(tb, sats)

	var txid string

	n.WalletCall(tb, "sendtoaddress", &txid, address, json.Number(FormatBTC(sats)))

	return txid
}

// Fund pays sats to address and mines one block so the payment is confirmed. It returns the
// txid.
func (n *Node) Fund(tb testing.TB, address string, sats int64) string {
	tb.Helper()

	txid := n.Send(tb, address, sats)
	n.Mine(tb, 1)

	return txid
}

// ensureSpendable mines to the wallet until its trusted balance covers sats plus a fee margin.
// Coinbase outputs mature after 100 blocks, so the first round mines 101. Mining is lazy
// because the regtest subsidy halves every 150 blocks and a shared node is mined by every test.
func (n *Node) ensureSpendable(tb testing.TB, sats int64) {
	tb.Helper()

	const feeMargin = 100_000

	for range 5 {
		var balance json.Number

		n.WalletCall(tb, "getbalance", &balance)

		have, err := ParseBTC(balance.String())
		require.NoError(tb, err)

		if have >= sats+feeMargin {
			return
		}

		n.Mine(tb, CoinbaseMaturity+1)
	}

	require.FailNow(tb, "regtest wallet cannot cover the amount", "%d sats", sats)
}

func (n *Node) requireRegtest(tb testing.TB) {
	tb.Helper()

	var info struct {
		Chain string `json:"chain"`
	}

	n.Call(tb, "getblockchaininfo", &info)
	require.Equal(tb, "regtest", info.Chain, "refusing to use a node that is not on regtest")
}

func (n *Node) createWallet(tb testing.TB) {
	tb.Helper()

	n.WalletName = "regtest-" + randomHex(8)
	n.Call(tb, "createwallet", nil, n.WalletName)
	n.wallet = n.client.WithWallet(n.WalletName)
	n.minerAddress = n.NewAddress(tb)
}

// debugLogTail returns the end of the node's debug.log, for startup failures.
func (n *Node) debugLogTail() string {
	raw, err := os.ReadFile(filepath.Join(n.DataDir, "regtest", "debug.log"))
	if err != nil {
		return "no debug.log: " + err.Error()
	}

	const keep = 2000
	if len(raw) > keep {
		raw = raw[len(raw)-keep:]
	}

	return strings.TrimSpace(string(raw))
}

func freePort() (int, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("find a free port: %w", err)
	}
	defer listener.Close()

	addr, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		return 0, fmt.Errorf("unexpected listener address %T", listener.Addr())
	}

	return addr.Port, nil
}

func randomHex(bytes int) string {
	buf := make([]byte, bytes)
	_, _ = rand.Read(buf) // crypto/rand.Read never returns an error

	return hex.EncodeToString(buf)
}
