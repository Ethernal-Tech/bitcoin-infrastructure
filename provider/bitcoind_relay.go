package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// The calls of the relayer: sendrawtransaction, getmempoolentry, getrawmempool, estimatesmartfee,
// testmempoolaccept and submitpackage.

// MempoolEntry is what a node knows about a transaction in its mempool.
type MempoolEntry struct {
	VSize  int64
	Weight int64
	// Time is when the transaction entered the mempool, Unix seconds; Height the chain height
	// at that moment.
	Time   int64
	Height int64
	// BaseFee is the fee in satoshis, ModifiedFee the fee after prioritisation.
	BaseFee     int64
	ModifiedFee int64
	// Ancestor* and Descendant* include the transaction itself.
	AncestorCount   int64
	AncestorSize    int64
	AncestorFee     int64
	DescendantCount int64
	DescendantSize  int64
	DescendantFee   int64
	// Depends are the unconfirmed parents, SpentBy the unconfirmed children.
	Depends []chainhash.Hash
	SpentBy []chainhash.Hash
}

type rawFees struct {
	Base             json.Number `json:"base"`
	Modified         json.Number `json:"modified"`
	Ancestor         json.Number `json:"ancestor"`
	Descendant       json.Number `json:"descendant"`
	EffectiveFeeRate json.Number `json:"effective-feerate"`
}

// GetMempoolEntry returns the mempool entry of txid (getmempoolentry), or ErrNotFound when the
// transaction is not in the node's mempool.
func (c *BitcoindClient) GetMempoolEntry(ctx context.Context, txid chainhash.Hash) (*MempoolEntry, error) {
	var raw struct {
		VSize           int64    `json:"vsize"`
		Weight          int64    `json:"weight"`
		Time            int64    `json:"time"`
		Height          int64    `json:"height"`
		AncestorCount   int64    `json:"ancestorcount"`
		AncestorSize    int64    `json:"ancestorsize"`
		DescendantCount int64    `json:"descendantcount"`
		DescendantSize  int64    `json:"descendantsize"`
		Depends         []string `json:"depends"`
		SpentBy         []string `json:"spentby"`
		Fees            rawFees  `json:"fees"`
	}

	if err := c.call(ctx, "getmempoolentry", &raw, txid.String()); err != nil {
		return nil, notFoundOnCode(err, rpcCodeInvalidAddressOrKey)
	}

	entry := &MempoolEntry{
		VSize: raw.VSize, Weight: raw.Weight, Time: raw.Time, Height: raw.Height,
		AncestorCount: raw.AncestorCount, AncestorSize: raw.AncestorSize,
		DescendantCount: raw.DescendantCount, DescendantSize: raw.DescendantSize,
	}

	var err error

	for _, f := range []struct {
		dst *int64
		src json.Number
	}{
		{&entry.BaseFee, raw.Fees.Base}, {&entry.ModifiedFee, raw.Fees.Modified},
		{&entry.AncestorFee, raw.Fees.Ancestor}, {&entry.DescendantFee, raw.Fees.Descendant},
	} {
		if f.src == "" {
			continue
		}

		if *f.dst, err = btcToSats(f.src); err != nil {
			return nil, fmt.Errorf("getmempoolentry: fees: %w", err)
		}
	}

	if entry.Depends, err = parseHashes(raw.Depends); err != nil {
		return nil, fmt.Errorf("getmempoolentry: depends: %w", err)
	}

	if entry.SpentBy, err = parseHashes(raw.SpentBy); err != nil {
		return nil, fmt.Errorf("getmempoolentry: spentby: %w", err)
	}

	return entry, nil
}

// GetRawMempool returns the txids in the node's mempool (getrawmempool).
func (c *BitcoindClient) GetRawMempool(ctx context.Context) ([]chainhash.Hash, error) {
	var txids []string
	if err := c.call(ctx, "getrawmempool", &txids); err != nil {
		return nil, err
	}

	hashes, err := parseHashes(txids)
	if err != nil {
		return nil, fmt.Errorf("getrawmempool: %w", err)
	}

	return hashes, nil
}

// FeeEstimate is the answer of estimatesmartfee.
type FeeEstimate struct {
	// FeeRate is the estimated rate in sat/vB.
	FeeRate FeeRate
	// Blocks is the target the estimate was made for, which can be higher than the one asked
	// for when the node lacks data for it.
	Blocks int64
}

// EstimateSmartFee returns the node's fee estimate for confirmation within confTarget blocks
// (estimatesmartfee, converting its BTC/kvB to sat/vB). It returns ErrNoFeeEstimate when the
// node has no estimate, as on regtest or a node that has just started.
func (c *BitcoindClient) EstimateSmartFee(ctx context.Context, confTarget int) (FeeEstimate, error) {
	var raw struct {
		FeeRate json.Number `json:"feerate"`
		Errors  []string    `json:"errors"`
		Blocks  int64       `json:"blocks"`
	}

	if err := c.call(ctx, "estimatesmartfee", &raw, confTarget); err != nil {
		return FeeEstimate{}, err
	}

	if raw.FeeRate == "" {
		return FeeEstimate{}, fmt.Errorf("%w: %s", ErrNoFeeEstimate, strings.Join(raw.Errors, "; "))
	}

	rate, err := btcPerKvBToFeeRate(raw.FeeRate, c.maxFeeRate)
	if err != nil {
		return FeeEstimate{}, fmt.Errorf("estimatesmartfee: %w", err)
	}

	return FeeEstimate{FeeRate: rate, Blocks: raw.Blocks}, nil
}

// MempoolAcceptResult is the verdict testmempoolaccept gives for one transaction.
type MempoolAcceptResult struct {
	Txid  chainhash.Hash
	Wtxid chainhash.Hash
	// Allowed is true when the node would accept the transaction into its mempool.
	Allowed bool
	// VSize, Fee (satoshis) and EffectiveFeeRate (the rate of the transaction together with
	// the unconfirmed ancestors or package it needs) are set when Allowed is true.
	VSize            int64
	Fee              int64
	EffectiveFeeRate FeeRate
	// RejectReason is the node's reason when Allowed is false, PackageError the reason the
	// whole package failed, which leaves some transactions unevaluated.
	RejectReason string
	PackageError string
}

// Err is nil when the transaction is allowed. Otherwise it wraps ErrRejected, and the sentinel
// of the reason when there is one (ErrAlreadyKnown, ErrMissingInputs, ...).
func (r MempoolAcceptResult) Err() error {
	if r.Allowed {
		return nil
	}

	reason := r.RejectReason
	if reason == "" {
		reason = r.PackageError
	}

	if reason == "" {
		reason = "not evaluated"
	}

	if sentinel := mapRejection(reason); sentinel != nil {
		return fmt.Errorf("%w: %w: %s", ErrRejected, sentinel, reason)
	}

	return fmt.Errorf("%w: %s", ErrRejected, reason)
}

// TestMempoolAccept asks the node whether it would accept the transactions into its mempool,
// without adding them (testmempoolaccept). One transaction is tested alone. Several are tested
// as a package, which must be sorted so that parents come before their children and may hold at
// most 25 transactions; this is how a TRUC parent with a pay-to-anchor output is checked
// together with its child. The results are in the order of txs. A refused transaction is not an
// error: it comes back with Allowed false (see MempoolAcceptResult.Err).
func (c *BitcoindClient) TestMempoolAccept(ctx context.Context, txs ...*wire.MsgTx) ([]MempoolAcceptResult, error) {
	rawTxs, err := encodeTxs(txs)
	if err != nil {
		return nil, err
	}

	byTxid := make(map[chainhash.Hash]int, len(txs))
	byWtxid := make(map[chainhash.Hash]int, len(txs))

	for i, tx := range txs {
		txid, wtxid := tx.TxHash(), tx.WitnessHash()
		if _, dup := byTxid[txid]; dup {
			return nil, fmt.Errorf("%w: testmempoolaccept: duplicate transaction %s", ErrInvalidArgument, txid)
		}

		if _, dup := byWtxid[wtxid]; dup {
			return nil, fmt.Errorf("%w: testmempoolaccept: duplicate transaction witness hash %s",
				ErrInvalidArgument, wtxid)
		}

		byTxid[txid], byWtxid[wtxid] = i, i
	}

	var raw []struct {
		Txid         string  `json:"txid"`
		Wtxid        string  `json:"wtxid"`
		PackageError string  `json:"package-error"`
		Allowed      bool    `json:"allowed"`
		VSize        int64   `json:"vsize"`
		RejectReason string  `json:"reject-reason"`
		Fees         rawFees `json:"fees"`
	}

	if err := c.call(ctx, "testmempoolaccept", &raw, rawTxs); err != nil {
		return nil, err
	}

	if len(raw) != len(txs) {
		return nil, fmt.Errorf("%w: testmempoolaccept: %d results for %d transactions",
			ErrInvalidResponse, len(raw), len(txs))
	}

	// Results are matched to the submitted transactions by identity, not by position: the
	// node's answer is not trusted to be in the order of the request.
	results := make([]MempoolAcceptResult, len(txs))
	seen := make([]bool, len(txs))

	for _, r := range raw {
		res := MempoolAcceptResult{
			Allowed: r.Allowed, VSize: r.VSize, RejectReason: r.RejectReason, PackageError: r.PackageError,
		}

		if res.Txid, err = parseHash("testmempoolaccept", r.Txid); err != nil {
			return nil, err
		}

		if r.Wtxid != "" {
			if res.Wtxid, err = parseHash("testmempoolaccept", r.Wtxid); err != nil {
				return nil, err
			}
		}

		if res.Fee, res.EffectiveFeeRate, err = parseFees(r.Fees, c.maxFeeRate); err != nil {
			return nil, fmt.Errorf("testmempoolaccept: %w", err)
		}

		// Matched on the witness hash when the node gives one, on the txid otherwise; the txid
		// must then agree.
		var (
			idx int
			ok  bool
		)

		if r.Wtxid != "" {
			idx, ok = byWtxid[res.Wtxid]
		} else {
			idx, ok = byTxid[res.Txid]
		}

		if !ok {
			return nil, fmt.Errorf("%w: testmempoolaccept: result for a transaction that was not submitted",
				ErrInvalidResponse)
		}

		if txs[idx].TxHash() != res.Txid {
			return nil, fmt.Errorf("%w: testmempoolaccept: wtxid does not belong to txid %s",
				ErrInvalidResponse, res.Txid)
		}

		if seen[idx] {
			return nil, fmt.Errorf("%w: testmempoolaccept: two results for txid %s", ErrInvalidResponse, res.Txid)
		}

		seen[idx] = true
		results[idx] = res
	}

	return results, nil
}

// PackageTxResult is the outcome of one transaction of a submitted package.
type PackageTxResult struct {
	Txid  chainhash.Hash
	Wtxid chainhash.Hash
	// VSize, Fee (satoshis) and EffectiveFeeRate are set when the transaction was accepted.
	VSize            int64
	Fee              int64
	EffectiveFeeRate FeeRate
	// Error is the node's reason when it did not accept the transaction.
	Error string
}

// PackageResult is the outcome of submitpackage.
type PackageResult struct {
	// Message is "success" when every transaction was accepted.
	Message string
	// Txs holds one result per submitted transaction, in submission order.
	Txs []PackageTxResult
	// Replaced lists the mempool transactions the package replaced.
	Replaced []chainhash.Hash
}

// SubmitPackage submits a package to the node's mempool (submitpackage): a transaction with its
// unconfirmed parents, sorted parents first, at most 25. A package of one parent and one child
// is how a TRUC parent with a pay-to-anchor output enters the mempool together with the child
// that pays its fee.
//
// When the node does not accept every transaction the result is returned with an error that
// wraps ErrPackageRejected, and ErrRejected plus the sentinel of the reason (ErrAlreadyKnown,
// ErrMissingInputs, ...) of each transaction the node refused. Without a result the error is
// the RPC error, such as ErrMethodNotFound on a provider without submitpackage.
func (c *BitcoindClient) SubmitPackage(ctx context.Context, txs []*wire.MsgTx) (*PackageResult, error) {
	rawTxs, err := encodeTxs(txs)
	if err != nil {
		return nil, err
	}

	var raw struct {
		PackageMsg string `json:"package_msg"`
		TxResults  map[string]struct {
			Txid  string  `json:"txid"`
			VSize int64   `json:"vsize"`
			Fees  rawFees `json:"fees"`
			Error string  `json:"error"`
		} `json:"tx-results"`
		Replaced []string `json:"replaced-transactions"`
	}

	if err := c.call(ctx, "submitpackage", &raw, rawTxs); err != nil {
		return nil, err
	}

	result := &PackageResult{Message: raw.PackageMsg, Txs: make([]PackageTxResult, len(txs))}

	if result.Replaced, err = parseHashes(raw.Replaced); err != nil {
		return nil, fmt.Errorf("submitpackage: replaced-transactions: %w", err)
	}

	// tx-results is keyed by wtxid; put the results back in submission order.
	var rejections []error

	for i, tx := range txs {
		wtxid := tx.WitnessHash()
		res := PackageTxResult{Txid: tx.TxHash(), Wtxid: wtxid}

		if r, ok := raw.TxResults[wtxid.String()]; ok {
			res.VSize, res.Error = r.VSize, r.Error

			if res.Fee, res.EffectiveFeeRate, err = parseFees(r.Fees, c.maxFeeRate); err != nil {
				return nil, fmt.Errorf("submitpackage: %w", err)
			}
		}

		if res.Error != "" {
			rejections = append(rejections, MempoolAcceptResult{RejectReason: res.Error}.Err())
		}

		result.Txs[i] = res
	}

	if raw.PackageMsg == "success" {
		return result, nil
	}

	rejections = append([]error{fmt.Errorf("%w: %s", ErrPackageRejected, raw.PackageMsg)}, rejections...)

	return result, errors.Join(rejections...)
}

// Broadcast submits tx with sendrawtransaction. It is ITxProvider.Broadcast; see there for the
// typed errors. bitcoind answers a transaction that is already in its mempool with the txid, not
// an error, so a retry after a timeout is harmless; ErrAlreadyInChain is what a transaction that
// was mined in the meantime gets. With ErrAlreadyKnown or ErrAlreadyInChain the txid computed
// from tx is returned along with the error.
func (c *BitcoindClient) Broadcast(ctx context.Context, tx *wire.MsgTx) (chainhash.Hash, error) {
	rawTx, err := encodeTx(tx)
	if err != nil {
		return chainhash.Hash{}, err
	}

	var txid string
	if err := c.call(ctx, "sendrawtransaction", &txid, rawTx); err != nil {
		return broadcastResult(tx, err)
	}

	got, err := parseHash("sendrawtransaction", txid)
	if err != nil {
		return chainhash.Hash{}, err
	}

	if got != tx.TxHash() {
		return chainhash.Hash{}, fmt.Errorf("sendrawtransaction: %w: node returned txid %s for transaction %s",
			ErrInvalidResponse, got, tx.TxHash())
	}

	return got, nil
}

// broadcastResult returns the local txid with an "already there" error, which callers treat as
// success, and the zero hash with any other error.
func broadcastResult(tx *wire.MsgTx, err error) (chainhash.Hash, error) {
	if errors.Is(err, ErrAlreadyKnown) || errors.Is(err, ErrAlreadyInChain) {
		return tx.TxHash(), err
	}

	return chainhash.Hash{}, err
}

func encodeTxs(txs []*wire.MsgTx) ([]string, error) {
	if len(txs) == 0 {
		return nil, errors.New("no transactions")
	}

	rawTxs := make([]string, len(txs))

	for i, tx := range txs {
		var err error
		if rawTxs[i], err = encodeTx(tx); err != nil {
			return nil, err
		}
	}

	return rawTxs, nil
}

func parseHashes(in []string) ([]chainhash.Hash, error) {
	out := make([]chainhash.Hash, len(in))

	for i, s := range in {
		hash, err := chainhash.NewHashFromStr(s)
		if err != nil {
			return nil, err
		}

		out[i] = *hash
	}

	return out, nil
}

// parseFees converts the fees object of testmempoolaccept and submitpackage: the base fee in
// BTC and the effective fee rate in BTC/kvB; both are absent for a transaction not accepted.
func parseFees(f rawFees, maxRate FeeRate) (fee int64, rate FeeRate, err error) {
	if f.Base != "" {
		if fee, err = btcToSats(f.Base); err != nil {
			return 0, 0, fmt.Errorf("fee: %w", err)
		}
	}

	if f.EffectiveFeeRate != "" {
		if rate, err = btcPerKvBToFeeRate(f.EffectiveFeeRate, maxRate); err != nil {
			return 0, 0, fmt.Errorf("effective %w", err)
		}
	}

	return fee, rate, nil
}
