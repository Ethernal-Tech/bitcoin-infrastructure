// Command provider-check tells whether a Bitcoin node, own or hosted, can serve a validator or the relayer.
//
//	provider-check -config node.json
//	provider-check -config node.json -role indexer -start-height 150000 -blocks 100
//
// It makes every call the bridge makes, through the same client, and prints one line per call. The exit
// code is 1 when a call the role needs does not work. The roles are "indexer" (every validator),
// "relayer" and "all" (the default).
//
// Nothing is broadcast: the transactions it sends spend outputs that do not exist. A node refuses such a
// transaction for its missing inputs only after its form passed the relay policy, so the answer tells
// whether the node takes version 3 (TRUC) transactions with a pay-to-anchor output. The rules that need
// existing inputs (fees, the limits on a TRUC child) are not covered.
//
// The config is the JSON of provider.BitcoindConfig, for example {"url": "https://...", "network":
// "testnet4"}. The URL may hold an API key; it is never printed. A call is tried once unless the config
// sets retry.retryCount, so that a flaky endpoint shows.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
)

const defaultBlocks = 20

var errNotUsable = errors.New("the endpoint cannot serve this role")

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Stdout)

	stop()

	if err != nil {
		fmt.Fprintln(os.Stderr, "provider-check:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	var (
		configPath, roleName string
		opts                 options
	)

	flags := flag.NewFlagSet("provider-check", flag.ContinueOnError)
	flags.SetOutput(out)
	flags.StringVar(&configPath, "config", "", "config file")
	flags.StringVar(&roleName, "role", "all", "what the endpoint is for: indexer, relayer or all")
	flags.Int64Var(&opts.startHeight, "start-height", 1, "first block the indexer needs")
	flags.IntVar(&opts.blocks, "blocks", defaultBlocks, "blocks to fetch in a row to measure the speed of a catch-up")
	flags.BoolVar(&opts.skipScan, "skip-scan", false, "do not run scantxoutset, which takes minutes on mainnet")

	if err := flags.Parse(args); err != nil {
		return err
	}

	if flags.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}

	role, ok := map[string]role{"indexer": roleIndexer, "relayer": roleRelayer, "all": roleIndexer | roleRelayer}[roleName]
	if !ok {
		return fmt.Errorf("unknown role %q", roleName)
	}

	if opts.startHeight < 0 || opts.blocks < 1 {
		return errors.New("start-height must not be negative and blocks must be positive")
	}

	cfg, err := readConfig(configPath)
	if err != nil {
		return err
	}

	client, err := provider.NewBitcoindClient(cfg)
	if err != nil {
		return err
	}

	c := &checker{client: client, network: cfg.Network, options: opts}
	c.run(ctx)

	if err := ctx.Err(); err != nil {
		return err
	}

	if !report(out, c.results, role) {
		return errNotUsable
	}

	return nil
}

func readConfig(path string) (provider.BitcoindConfig, error) {
	var cfg provider.BitcoindConfig

	raw, err := os.ReadFile(path)
	if err != nil {
		return cfg, fmt.Errorf("read config: %w", err)
	}

	if err := json.Unmarshal(raw, &cfg); err != nil {
		return cfg, fmt.Errorf("parse config: %w", err)
	}

	if cfg.Retry.RetryCount == 0 {
		cfg.Retry.RetryCount = 1
	}

	return cfg, nil
}
