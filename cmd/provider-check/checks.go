package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
)

// role is a set of the components an endpoint serves.
type role int

const (
	roleValidator role = 1 << iota
	roleRelayer

	// optional marks a check that no role fails on today.
	optional role = 0
)

const (
	// minVersion is the first Bitcoin Core release with the whole mempool policy of the relayer.
	minVersion = 290000

	trucVersion = 3
	// probeValue is the value in satoshis of the ordinary outputs of the probe transactions.
	probeValue = 10_000
	feeTarget  = 6
)

var (
	errSkipped   = errors.New("skipped")
	errNoData    = errors.New("not run, an earlier call failed")
	errWrongNode = errors.New("wrong node")
)

type options struct {
	startHeight int64
	blocks      int
	skipScan    bool
}

type result struct {
	call   string
	needed role
	took   time.Duration
	detail string
	err    error
}

// checker runs the checks in order; later ones use what earlier ones found.
type checker struct {
	options

	client  *provider.BitcoindClient
	network common.Network
	results []result

	tip       *provider.BlockHeader
	block     *provider.Block
	mempoolTx *chainhash.Hash
}

func (c *checker) check(call string, needed role, f func() (string, error)) {
	start := time.Now().UTC()
	detail, err := f()
	took := time.Since(start)

	if err != nil && !errors.Is(err, errSkipped) {
		detail = strings.TrimPrefix(detail+"; "+err.Error(), "; ")
	}

	// the detail can hold what the endpoint wrote
	detail = printable(c.client.Scrub(detail))
	c.results = append(c.results, result{call: call, needed: needed, took: took, detail: detail, err: err})
}

func (c *checker) run(ctx context.Context) {
	c.check("getnetworkinfo", optional, func() (string, error) { return c.version(ctx) })
	c.checkChain(ctx)
	c.checkMempool(ctx)
	c.checkRelay(ctx)

	c.check("scantxoutset", roleRelayer, func() (string, error) { return c.scan(ctx) })
}

// version is optional: a provider may hide it, and the policy checks tell what matters.
func (c *checker) version(ctx context.Context) (string, error) {
	version, name, err := c.client.GetNodeVersion(ctx)
	if err != nil {
		return "", err
	}

	detail := fmt.Sprintf("%d %s", version, name)
	if version < minVersion {
		return detail, fmt.Errorf("%w: the relayer needs %d or newer", errWrongNode, minVersion)
	}

	return detail, nil
}

func (c *checker) checkChain(ctx context.Context) {
	c.check("getblockhash", roleValidator|roleRelayer, func() (string, error) {
		params, err := c.network.Params()
		if err != nil {
			return "", err
		}

		genesis, err := c.client.GetBlockHash(ctx, 0)
		if err != nil {
			return "", err
		}

		if genesis != *params.GenesisHash {
			return "", fmt.Errorf("%w: its genesis block is not that of %s", errWrongNode, c.network)
		}

		return c.network.String(), nil
	})

	var best *chainhash.Hash

	c.check("getbestblockhash", roleValidator|roleRelayer, func() (string, error) {
		hash, err := c.client.GetBestBlockHash(ctx)
		if err != nil {
			return "", err
		}

		best = &hash

		return "", nil
	})

	c.check("getblockheader", roleValidator|roleRelayer, func() (string, error) {
		if best == nil {
			return "", errNoData
		}

		header, err := c.client.GetBlockHeader(ctx, *best)
		if err != nil {
			return "", err
		}

		c.tip = &header

		return fmt.Sprintf("tip %d, %s old", header.Height,
			time.Since(time.Unix(header.Time, 0)).Truncate(time.Second)), nil
	})

	c.check("getblock 3 (tip)", roleValidator, func() (string, error) {
		if c.tip == nil {
			return "", errNoData
		}

		block, err := c.client.GetBlockAtHeight(ctx, c.tip.Hash, c.tip.Height)
		if err != nil {
			return "", err
		}

		c.block = block

		return fmt.Sprintf("%d transactions", len(block.Txs)), nil
	})

	c.check("getblock 3 (history)", roleValidator, func() (string, error) { return c.history(ctx) })
	c.check("getblock 3 (catch-up)", roleValidator, func() (string, error) { return c.catchUp(ctx) })
}

func (c *checker) blockAt(ctx context.Context, height int64) error {
	hash, err := c.client.GetBlockHash(ctx, height)
	if err != nil {
		return err
	}

	_, err = c.client.GetBlockAtHeight(ctx, hash, height)

	return err
}

// history checks the first block the indexer needs. When the node does not have it, it looks for the
// lowest one it has: a pruned node has every block from some height on.
func (c *checker) history(ctx context.Context) (string, error) {
	if c.block == nil {
		return "", errNoData
	}

	if c.startHeight > c.tip.Height {
		return "", fmt.Errorf("%w: its tip %d is below the start height %d", errWrongNode, c.tip.Height, c.startHeight)
	}

	first := c.blockAt(ctx, c.startHeight)
	if first == nil {
		return fmt.Sprintf("block %d is there", c.startHeight), nil
	}

	// a limit or an outage says nothing about the history
	var rpcErr *provider.RPCError
	if !errors.As(first, &rpcErr) && !errors.Is(first, provider.ErrPrevoutsUnavailable) {
		return "", fmt.Errorf("block %d: %w", c.startHeight, first)
	}

	missing, has := c.startHeight, c.tip.Height
	for has-missing > 1 && ctx.Err() == nil {
		if mid := missing + (has-missing)/2; c.blockAt(ctx, mid) == nil {
			has = mid
		} else {
			missing = mid
		}
	}

	return fmt.Sprintf("blocks from about %d on", has), fmt.Errorf("block %d: %w", c.startHeight, first)
}

// catchUp fetches the newest blocks one after another, as the indexer does after downtime.
func (c *checker) catchUp(ctx context.Context) (string, error) {
	if c.block == nil || c.startHeight > c.tip.Height {
		return "", errNoData
	}

	start, first := time.Now().UTC(), max(c.tip.Height-int64(c.blocks)+1, c.startHeight)

	for height := first; height <= c.tip.Height; height++ {
		if err := c.blockAt(ctx, height); err != nil {
			return "", fmt.Errorf("after %d blocks in %s: %w", height-first,
				time.Since(start).Truncate(time.Millisecond), err)
		}
	}

	count := c.tip.Height - first + 1

	return fmt.Sprintf("%d blocks, %.1f per second", count, float64(count)/time.Since(start).Seconds()), nil
}

func (c *checker) checkMempool(ctx context.Context) {
	c.check("getrawmempool", roleRelayer, func() (string, error) {
		txids, err := c.client.GetRawMempool(ctx)
		if err != nil {
			return "", err
		}

		if len(txids) > 0 {
			c.mempoolTx = &txids[0]
		}

		return fmt.Sprintf("%d transactions", len(txids)), nil
	})

	// A transaction can leave the mempool between the calls, and a mempool can be empty. "Not found"
	// is a proper answer then: the call is there.
	c.check("getmempoolentry", roleRelayer, func() (string, error) {
		_, err := c.client.GetMempoolEntry(ctx, c.mempoolTxID())
		if errors.Is(err, provider.ErrNotFound) {
			return "works, but found no transaction to show", nil
		}

		return "", err
	})

	// a validator looks up deposits that are not in a block yet
	c.check("getrawtransaction (mempool)", roleValidator|roleRelayer, func() (string, error) {
		_, err := c.client.GetTx(ctx, c.mempoolTxID())
		if errors.Is(err, provider.ErrNotFound) || errors.Is(err, provider.ErrTxIndexRequired) {
			return "works, but found no transaction to show", nil
		}

		return "", err
	})

	c.check("getrawtransaction (txindex)", roleRelayer, func() (string, error) {
		if c.block != nil && len(c.block.Txs) > 0 {
			_, err := c.client.GetTx(ctx, c.block.Txs[0].Txid)

			return "", err
		}

		// Without a block to take a transaction from: only a node with a finished index says for an unknown
		// one "No such mempool or blockchain transaction".
		_, err := c.client.GetTx(ctx, randomHash())
		if errors.Is(err, provider.ErrNotFound) && strings.Contains(err.Error(), "or blockchain transaction") {
			return "has the index, not tried with a transaction", nil
		}

		return "", err
	})

	c.check("estimatesmartfee", roleRelayer, func() (string, error) {
		rate, err := c.client.EstimateFeeRate(ctx, feeTarget)
		if errors.Is(err, provider.ErrNoFeeEstimate) {
			return "works, but the node has no estimate now", nil
		}

		if err != nil {
			return "", err
		}

		return fmt.Sprintf("%v sat/vB for %d blocks", rate, feeTarget), nil
	})
}

func (c *checker) mempoolTxID() chainhash.Hash {
	if c.mempoolTx != nil {
		return *c.mempoolTx
	}

	return randomHash()
}

func (c *checker) checkRelay(ctx context.Context) {
	parent := probeTx(false)
	child := probeChild(parent)

	c.check("testmempoolaccept (TRUC, P2A)", roleRelayer, func() (string, error) {
		return c.accepts(ctx, parent)
	})

	c.check("testmempoolaccept (package)", roleRelayer, func() (string, error) {
		return c.accepts(ctx, parent, child)
	})

	c.check("testmempoolaccept (2 OP_RETURN)", optional, func() (string, error) {
		_, err := c.accepts(ctx, probeTx(true))

		return "needed only to pay out runes, Core 30 or newer", err
	})

	c.check("submitpackage", roleRelayer, func() (string, error) {
		res, err := c.client.SubmitPackage(ctx, []*wire.MsgTx{parent, child})
		if res != nil && res.Txs[0].Error != "" {
			// the parent's own reason: the child misses its inputs whatever is wrong with the parent
			err = provider.MempoolAcceptResult{RejectReason: res.Txs[0].Error}.Err()
		}

		return refusedForInputs(err)
	})

	c.check("sendrawtransaction", roleRelayer, func() (string, error) {
		_, err := c.client.Broadcast(ctx, parent)

		return refusedForInputs(err)
	})
}

func (c *checker) accepts(ctx context.Context, txs ...*wire.MsgTx) (string, error) {
	results, err := c.client.TestMempoolAccept(ctx, txs...)
	if err != nil {
		return "", err
	}

	return refusedForInputs(results[0].Err())
}

// refusedForInputs is the check of an answer to a probe transaction: the only thing wrong with it must
// be its missing inputs.
func refusedForInputs(err error) (string, error) {
	switch {
	case errors.Is(err, provider.ErrMissingInputs):
		return "refused only for the missing inputs, as it must be", nil
	case err == nil:
		return "", fmt.Errorf("%w: it accepted a transaction whose inputs do not exist", errWrongNode)
	default:
		return "", err
	}
}

func (c *checker) scan(ctx context.Context) (string, error) {
	if c.skipScan {
		return "", errSkipped
	}

	owner, err := wallet.GenerateWallet()
	if err != nil {
		return "", err
	}

	address, err := wallet.P2TRAddress(owner.MultiSig.PublicKey(), c.network)
	if err != nil {
		return "", err
	}

	_, err = c.client.GetUtxos(ctx, address)

	return "", err
}

// probeTx has the form of a payout: version 3, a payment, the batch tag and the anchor. Its input
// does not exist.
func probeTx(twoOpReturns bool) *wire.MsgTx {
	tx := wire.NewMsgTx(trucVersion)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: randomHash()}, nil, nil))
	tx.AddTxOut(wire.NewTxOut(probeValue, probeScript()))
	tx.AddTxOut(wire.NewTxOut(0, txbuilder.BatchTagScript(1)))

	if twoOpReturns {
		tx.AddTxOut(wire.NewTxOut(0, txbuilder.BatchTagScript(2)))
	}

	tx.AddTxOut(wire.NewTxOut(txbuilder.AnchorValue, txbuilder.AnchorScript()))

	return tx
}

// probeChild has the form of the relayer's boost: it spends the anchor and an input for the fee.
func probeChild(parent *wire.MsgTx) *wire.MsgTx {
	tx := wire.NewMsgTx(trucVersion)
	anchor := wire.OutPoint{Hash: parent.TxHash(), Index: uint32(len(parent.TxOut) - 1)} //nolint:gosec // 3 or 4 outputs
	tx.AddTxIn(wire.NewTxIn(&anchor, nil, nil))
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: randomHash()}, nil, nil))
	tx.AddTxOut(wire.NewTxOut(probeValue, probeScript()))

	return tx
}

// probeScript is a P2WSH script nobody can spend.
func probeScript() []byte {
	hash := randomHash()

	return append([]byte{txscript.OP_0, txscript.OP_DATA_32}, hash[:]...)
}

func randomHash() (hash chainhash.Hash) {
	_, _ = rand.Read(hash[:]) // never fails since Go 1.24

	return hash
}

// printable drops the control characters of a text the endpoint sent, so it cannot steer the terminal.
func printable(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}

		return ' '
	}, text)
}

// report prints the results and tells whether everything the role needs works.
func report(out io.Writer, results []result, want role) bool {
	var failed []string

	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)

	fmt.Fprintln(table, "CALL\tRESULT\tTIME\tDETAIL")

	for _, r := range results {
		required := r.needed&want != 0
		if !required && r.needed != optional {
			continue
		}

		status := "ok"

		switch {
		case errors.Is(r.err, errSkipped):
			status = "skipped"
		case r.err != nil && required:
			status = "FAIL"
		case r.err != nil:
			status = "no (optional)"
		}

		if r.err != nil && required {
			failed = append(failed, r.call)
		}

		fmt.Fprintf(table, "%s\t%s\t%s\t%s\n", r.call, status, r.took.Round(time.Millisecond), r.detail)
	}

	_ = table.Flush()

	if len(failed) > 0 {
		fmt.Fprintln(out, "\nNOT usable, failed or not checked:", strings.Join(failed, ", "))

		return false
	}

	fmt.Fprintln(out, "\nusable: every call this role needs works")

	return true
}
