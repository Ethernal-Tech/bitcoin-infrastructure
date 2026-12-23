// Command etch creates the bridged rune, once, with its whole supply at the bridging address.
//
//	etch key    -key etch.key
//	etch commit -config etch.json -key etch.key -sender <address> -fee-rate 5
//	etch reveal -config etch.json -key etch.key -commit <txid:vout> -fee-rate 5
//	etch reveal -config etch.json -key etch.key -commit <txid:vout> -fee-rate 5 -broadcast
//
// "key" writes a new key to a file. Keep the file until the reveal is confirmed: without it the satoshis
// of the commit are lost.
//
// "commit" prints an unsigned PSBT that pays the commit address from the sender, for the sender's wallet
// to sign and broadcast. Pass the UTXOs of the sender with runes or inscriptions in -exclude.
//
// "reveal" builds the etching and prints what it would create. Nothing is sent without -broadcast; with
// it, the command waits until the commit has enough confirmations, checks the etching again for the next
// block, asks the node whether it accepts it, and sends it.
//
// The config is the JSON of etching.Config with the node in "bitcoind" (provider.BitcoindConfig). To find
// the commit, the node needs txindex. That the name is still free must be checked with ord.
package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/wire/v2"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/etching"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/runes"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/sendtx"
)

const (
	defaultPollInterval = 30 * time.Second
	keySize             = 32
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Stdout)

	stop()

	if err != nil {
		fmt.Fprintln(os.Stderr, "etch:", err)
		os.Exit(1)
	}
}

type options struct {
	configPath, keyPath     string
	sender, exclude, commit string
	feeRate                 float64
	broadcast               bool
	poll                    time.Duration
}

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: etch key|commit|reveal [flags]")
	}

	var o options

	flags := flag.NewFlagSet("etch "+args[0], flag.ContinueOnError)
	flags.SetOutput(out)
	flags.StringVar(&o.keyPath, "key", "", "file with the key of the commit")

	command := map[string]func(context.Context, options, io.Writer) error{
		"key": createKey, "commit": commit, "reveal": reveal,
	}[args[0]]
	if command == nil {
		return fmt.Errorf("unknown command %q", args[0])
	}

	if args[0] != "key" {
		flags.StringVar(&o.configPath, "config", "", "config file")
		flags.Float64Var(&o.feeRate, "fee-rate", 0, "fee rate in sat/vB")
	}

	switch args[0] {
	case "commit":
		flags.StringVar(&o.sender, "sender", "", "address that pays the commit")
		flags.StringVar(&o.exclude, "exclude", "", "UTXOs of the sender not to spend, txid:vout separated by commas")
	case "reveal":
		flags.StringVar(&o.commit, "commit", "", "output that pays the commit address, txid:vout")
		flags.BoolVar(&o.broadcast, "broadcast", false, "send the etching; without it nothing is sent")
		flags.DurationVar(&o.poll, "poll", defaultPollInterval, "time between checks of the confirmations")
	}

	if err := flags.Parse(args[1:]); err != nil {
		return err
	}

	if flags.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}

	return command(ctx, o, out)
}

func createKey(_ context.Context, o options, out io.Writer) error {
	key, err := btcec.NewPrivateKey()
	if err != nil {
		return fmt.Errorf("create key: %w", err)
	}

	// never over an existing key: it can be the only one that spends a commit
	file, err := os.OpenFile(o.keyPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create key file: %w", err)
	}

	_, err = file.WriteString(hex.EncodeToString(key.Serialize()) + "\n")
	if err := errors.Join(err, file.Sync(), file.Close()); err != nil {
		return fmt.Errorf("write key file: %w", err)
	}

	fmt.Fprintln(out, "key written to", o.keyPath)

	return nil
}

func load(o options) (*etching.Etcher, *provider.BitcoindClient, *etching.Config, error) {
	var config struct {
		etching.Config

		Bitcoind provider.BitcoindConfig `json:"bitcoind"`
	}

	file, err := os.Open(o.configPath)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("open config: %w", err)
	}

	defer file.Close()

	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()

	if err := decoder.Decode(&config); err != nil {
		return nil, nil, nil, fmt.Errorf("read config: %w", err)
	}

	raw, err := os.ReadFile(o.keyPath)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read key: %w", err)
	}

	secret, err := hex.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(secret) != keySize {
		return nil, nil, nil, errors.New("the key file does not have a key of 32 bytes in hex")
	}

	key, _ := btcec.PrivKeyFromBytes(secret)

	etcher, err := etching.New(config.Config, key)
	if err != nil {
		return nil, nil, nil, err
	}

	config.Bitcoind.Network = config.Network

	client, err := provider.NewBitcoindClient(config.Bitcoind)
	if err != nil {
		return nil, nil, nil, err
	}

	return etcher, client, &config.Config, nil
}

func commit(ctx context.Context, o options, out io.Writer) error {
	etcher, client, config, err := load(o)
	if err != nil {
		return err
	}

	addr, err := etcher.CommitAddress()
	if err != nil {
		return err
	}

	value, err := etcher.CommitValue(provider.FeeRate(o.feeRate))
	if err != nil {
		return err
	}

	var excluded []wire.OutPoint

	for _, s := range strings.FieldsFunc(o.exclude, func(c rune) bool { return c == ',' }) {
		op, err := wire.NewOutPointFromString(strings.TrimSpace(s))
		if err != nil {
			return fmt.Errorf("excluded UTXO %q: %w", s, err)
		}

		excluded = append(excluded, *op)
	}

	tx, err := sendtx.CreateSendTx(ctx, client, sendtx.SendTxDto{
		Network: config.Network, SenderAddr: o.sender, FeeRate: provider.FeeRate(o.feeRate), ExcludedUtxos: excluded,
		Receivers: []sendtx.SendReceiver{{Addr: addr, Amount: uint64(value)}}, //nolint:gosec // positive
	})
	if err != nil {
		return err
	}

	psbt, err := tx.Base64()
	if err != nil {
		return err
	}

	return printJSON(out, map[string]any{
		"commitAddress": addr, "commitValue": value, "commitOutput": 0, "fee": tx.Fee, "psbt": psbt,
	})
}

func reveal(ctx context.Context, o options, out io.Writer) error {
	etcher, client, config, err := load(o)
	if err != nil {
		return err
	}

	outpoint, err := wire.NewOutPointFromString(o.commit)
	if err != nil {
		return fmt.Errorf("commit %q: %w", o.commit, err)
	}

	commitTx, err := client.GetTx(ctx, outpoint.Hash)
	if err != nil {
		return fmt.Errorf("get the commit: %w", err)
	}

	if int64(outpoint.Index) >= int64(len(commitTx.TxOut)) || !etcher.IsCommit(commitTx.TxOut[outpoint.Index]) {
		return fmt.Errorf("the output %s does not pay the commit address of this config and key", outpoint)
	}

	output := commitTx.TxOut[outpoint.Index]

	tx, err := etcher.Reveal(*outpoint, output.Value, provider.FeeRate(o.feeRate))
	if err != nil {
		return err
	}

	commitHeight, next, err := waitForCommit(ctx, client, outpoint, o)
	if err != nil {
		return err
	}

	report := map[string]any{
		"txid": tx.TxHash().String(), "name": config.Name, "symbol": config.Symbol, "divisibility": config.Divisibility,
		"supply": config.Premine.String(), "bridgingAddress": config.BridgingAddress,
		"commitConfirmations": max(next-commitHeight, 0), "broadcast": false,
	}

	checkHeight := next
	if !o.broadcast {
		// a dry run shows whether the etching is right once the commit is old enough
		checkHeight = max(next, commitHeight+runes.CommitConfirmations-1)
	}

	if err := etcher.Check(tx, output, commitHeight, checkHeight); err != nil {
		return err
	}

	if o.broadcast {
		if err := send(ctx, client, tx); err != nil {
			return err
		}

		report["broadcast"] = true
	}

	var raw strings.Builder
	if err := tx.Serialize(hex.NewEncoder(&raw)); err != nil {
		return fmt.Errorf("encode the reveal: %w", err)
	}

	report["hex"] = raw.String()

	return printJSON(out, report)
}

// waitForCommit returns the height of the commit and that of the next block. With -broadcast it waits
// until the commit has its confirmations; without, a commit that is not in a block counts as in the next.
func waitForCommit(
	ctx context.Context, client *provider.BitcoindClient, commit *wire.OutPoint, o options,
) (commitHeight, next int64, err error) {
	for {
		tip, err := client.GetTip(ctx)
		if err != nil {
			return 0, 0, fmt.Errorf("get the tip: %w", err)
		}

		status, err := client.GetTxStatus(ctx, commit.Hash)
		if err != nil {
			return 0, 0, fmt.Errorf("get the status of the commit: %w", err)
		}

		next, commitHeight = tip.Height+1, tip.Height+1
		if status.State == provider.TxStateConfirmed {
			commitHeight = status.BlockHeight
		}

		// one more than ord needs, so that a reorg of the last block does not matter
		if !o.broadcast || next-commitHeight >= runes.CommitConfirmations {
			return commitHeight, next, nil
		}

		select {
		case <-ctx.Done():
			return 0, 0, ctx.Err()
		case <-time.After(o.poll):
		}
	}
}

func send(ctx context.Context, client *provider.BitcoindClient, tx *wire.MsgTx) error {
	results, err := client.TestMempoolAccept(ctx, tx)
	if err != nil {
		return fmt.Errorf("test the reveal: %w", err)
	}

	if len(results) != 1 || !results[0].Allowed {
		return fmt.Errorf("the node refuses the reveal: %+v", results)
	}

	if _, err := client.Broadcast(ctx, tx); err != nil {
		return fmt.Errorf("broadcast the reveal: %w", err)
	}

	return nil
}

func printJSON(out io.Writer, value any) error {
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	encoder.SetEscapeHTML(false)

	return encoder.Encode(value)
}
