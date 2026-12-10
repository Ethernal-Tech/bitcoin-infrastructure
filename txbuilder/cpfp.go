package txbuilder

import (
	"cmp"
	"errors"
	"fmt"
	"slices"

	"github.com/btcsuite/btcd/wire/v2"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
)

const (
	// MaxChildVSize is the TRUC limit on a child transaction (1,000 vB).
	MaxChildVSize = 1_000
	// childSequence is the nSequence of the child's inputs. A child has no locktime, so it
	// only has to be below 0xffffffff for replaceability to be signalled (version 3 is
	// replaceable anyway).
	childSequence = 0xfffffffd
)

// ErrNoAnchor means a parent transaction has no pay-to-anchor output to spend.
var ErrNoAnchor = errors.New("parent has no anchor output")

// Parent is an unconfirmed transaction a relayer boosts through its P2A anchor.
type Parent struct {
	// Tx is the signed parent (a batch or a cancel): version 3 with one P2A output.
	Tx *wire.MsgTx
	// Fee is what the parent pays, in satoshis.
	Fee int64
	// VSize is the exact virtual size of the signed parent.
	VSize int
}

// BatchParent returns b as the parent of a boost, with its fee and its exact signed size.
func BatchParent(b *wallet.Batch) (*Parent, error) {
	vsize, _, err := b.SignedVSize()
	if err != nil {
		return nil, err
	}

	fee, _, err := Fees(b)
	if err != nil {
		return nil, err
	}

	return &Parent{Tx: b.Tx, Fee: fee, VSize: vsize}, nil
}

// CancelParent returns cancel_b as the parent of a boost. It is the parent of the child the
// relayer sends with it as a package when b was boosted and cancel_b alone cannot replace it.
func CancelParent(b *wallet.Batch) (*Parent, error) {
	if b == nil || b.Cancel == nil {
		return nil, fmt.Errorf("%w: the batch has no cancel", ErrInvalidParams)
	}

	_, vsize, err := b.SignedVSize()
	if err != nil {
		return nil, err
	}

	_, fee, err := Fees(b)
	if err != nil {
		return nil, err
	}

	return &Parent{Tx: b.Cancel, Fee: fee, VSize: vsize}, nil
}

// ChildParams are the inputs of BuildChild.
type ChildParams struct {
	Parent Parent
	// TargetFeeRate is the feerate in sat/kvB the package of parent and child must reach.
	TargetFeeRate int64
	// Candidates are the relayer's UTXOs. Only confirmed ones are used: a TRUC child may have
	// one unconfirmed parent, the batch. Their scripts must be of a type InputWeight knows
	// (P2WPKH, P2TR key path, P2PKH, P2SH-P2WPKH).
	Candidates []Input
	// ChangeScript receives what the boost does not pay as fee.
	ChangeScript []byte
	// MaxFee is the most the boost may pay, in satoshis. It is required (above zero) so that a
	// wrong or hostile feerate estimate cannot drain a relayer UTXO into the fee: a boost that
	// would pay more fails with ErrFeeTooHigh. For the package that replaces a batch with
	// cancel_b it must be at least ReplacedFee + IncrementalRelayFee x the package vsize (the
	// price Bitcoin Core asks of a replacement), or the boost cannot reach the target. The
	// relayer must alert on ErrFeeTooHigh: it means the batch is stuck until the cap is raised.
	MaxFee int64
	// IncrementalRelayFee is DefaultIncrementalRelayFee (sat/kvB) when zero.
	IncrementalRelayFee int64
	// MinRelayFee is DefaultMinRelayFee (sat/kvB) when zero: the child alone pays at least it.
	MinRelayFee int64
	// SiblingFee is the fee of a child the parent already has (a receiver attached one). The
	// boost evicts it and has to pay for it and for its own relay.
	SiblingFee int64
	// ReplacedFee is, when the parent is sent as a package that replaces transactions of the
	// mempool (cancel_b replacing b), the total fee of everything it replaces: b and every
	// descendant of b in the mempool (its boost child, or a receiver's child). Use ReplacedFee
	// to add them up. Core refuses the replacement if this is short.
	ReplacedFee int64
}

// Child is a boost transaction, unsigned.
type Child struct {
	// Tx spends the parent's anchor first and then the chosen UTXOs; version 3, one output.
	Tx *wire.MsgTx
	// Prevouts are the outputs the inputs of Tx spend, in input order, for signing: the anchor
	// (which needs no signature) and the relayer UTXOs.
	Prevouts []*wire.TxOut
	// Fee is what the child pays, in satoshis.
	Fee int64
	// VSize is the estimated signed size of the child (exact for P2TR key-path inputs).
	VSize int
	// AnchorIndex is the index of the anchor in the parent's outputs.
	AnchorIndex uint32
}

// BuildChild builds the relayer's CPFP boost: a version 3 transaction spending the parent's P2A
// anchor and as few of the relayer's UTXOs as pay for it (largest first), with one change
// output. It stays within MaxChildVSize.
//
// The fee is the largest of
//
//   - package: ceil(target x (parent vsize + child vsize)) - parent fee, so that the package
//     reaches the target feerate;
//   - relay: ceil(min relay fee x child vsize);
//   - sibling (when SiblingFee is set): sibling fee + ceil(incremental x child vsize);
//   - replacement (when ReplacedFee is set): replaced fee + ceil(incremental x package vsize) -
//     parent fee.
//
// It fails with ErrInsufficientFunds when the UTXOs cannot pay it and leave a change output
// above dust.
func BuildChild(p ChildParams) (*Child, error) {
	p.IncrementalRelayFee = cmp.Or(p.IncrementalRelayFee, DefaultIncrementalRelayFee)
	p.MinRelayFee = cmp.Or(p.MinRelayFee, DefaultMinRelayFee)

	anchor, err := p.validate()
	if err != nil {
		return nil, err
	}

	anchorOut := p.Parent.Tx.TxOut[anchor]
	parentHash := p.Parent.Tx.TxHash()

	candidates := make([]Input, 0, len(p.Candidates))

	for _, c := range p.Candidates {
		if c.Utxo.Confirmed {
			candidates = append(candidates, c)
		}
	}

	if err := rejectDuplicates(candidates); err != nil {
		return nil, err
	}

	slices.SortFunc(candidates, func(a, b Input) int {
		if c := cmp.Compare(b.Utxo.Value, a.Utxo.Value); c != 0 {
			return c
		}

		return compareOutPoints(a.Utxo.OutPoint, b.Utxo.OutPoint)
	})

	anchorIndex := uint32(anchor) //nolint:gosec // anchor is an index of TxOut
	anchorPoint := *wire.NewOutPoint(&parentHash, anchorIndex)

	for take := 1; take <= len(candidates); take++ {
		child, ok, err := p.attempt(anchorPoint, anchorOut, candidates[:take])
		if err != nil {
			return nil, err
		}

		if ok {
			child.AnchorIndex = anchorIndex

			return child, nil
		}
	}

	return nil, fmt.Errorf("%w: the relayer UTXOs cannot pay the boost and leave a change above dust",
		ErrInsufficientFunds)
}

func (p *ChildParams) validate() (anchor int, err error) {
	switch {
	case p.Parent.Tx == nil || len(p.Parent.Tx.TxOut) == 0:
		return 0, fmt.Errorf("%w: no parent transaction", ErrInvalidParams)
	case p.Parent.Tx.Version != wallet.BatchTxVersion:
		return 0, fmt.Errorf("%w: the parent has version %d, a child of it must be a TRUC transaction",
			ErrInvalidParams, p.Parent.Tx.Version)
	case p.Parent.VSize < 1 || p.Parent.VSize > maxPayoutVSize || p.Parent.Fee < 0 || p.Parent.Fee > maxSatoshi:
		return 0, fmt.Errorf("%w: parent size %d vB, fee %d sat", ErrInvalidParams, p.Parent.VSize, p.Parent.Fee)
	case p.MaxFee < 1 || p.MaxFee > maxSatoshi:
		return 0, fmt.Errorf("%w: maximum fee %d sat", ErrInvalidParams, p.MaxFee)
	case p.TargetFeeRate < 1 || p.TargetFeeRate > MaxBaseFeeRate:
		return 0, fmt.Errorf("%w: target fee rate %d sat/kvB is outside 1..%d",
			ErrInvalidParams, p.TargetFeeRate, MaxBaseFeeRate)
	case p.IncrementalRelayFee < 0 || p.IncrementalRelayFee > MaxBaseFeeRate ||
		p.MinRelayFee < 0 || p.MinRelayFee > MaxBaseFeeRate:
		return 0, fmt.Errorf("%w: incremental relay fee %d or minimum relay fee %d sat/kvB",
			ErrInvalidParams, p.IncrementalRelayFee, p.MinRelayFee)
	case p.SiblingFee < 0 || p.SiblingFee > maxSatoshi || p.ReplacedFee < 0 || p.ReplacedFee > maxSatoshi:
		return 0, fmt.Errorf("%w: sibling fee %d or replaced fee %d", ErrInvalidParams, p.SiblingFee, p.ReplacedFee)
	}

	if err := ValidateOutput(p.ChangeScript, DustThreshold(p.ChangeScript)); err != nil {
		return 0, fmt.Errorf("change script: %w", err)
	}

	if anchor = anchorIndex(p.Parent.Tx); anchor < 0 {
		return 0, ErrNoAnchor
	}

	return anchor, nil
}

// attempt builds the child for the chosen UTXOs. ok is false when they cannot pay for it.
func (p *ChildParams) attempt(anchorPoint wire.OutPoint, anchorOut *wire.TxOut, chosen []Input) (*Child, bool, error) {
	changeDust := DustThreshold(p.ChangeScript)

	child := &Child{Tx: wire.NewMsgTx(wallet.BatchTxVersion)}

	in := wire.NewTxIn(&anchorPoint, nil, nil)
	in.Sequence = childSequence

	child.Tx.AddTxIn(in)
	child.Prevouts = append(child.Prevouts, wire.NewTxOut(anchorOut.Value, anchorOut.PkScript))

	sz := newSizer([][]byte{p.ChangeScript})
	sz.addAnchorInput()

	total := anchorOut.Value

	for _, c := range chosen {
		if err := sz.addInput(c.PkScript); err != nil {
			return nil, false, err
		}

		in := wire.NewTxIn(&c.Utxo.OutPoint, nil, nil)
		in.Sequence = childSequence

		child.Tx.AddTxIn(in)
		child.Prevouts = append(child.Prevouts, wire.NewTxOut(c.Utxo.Value, c.PkScript))

		var err error
		if total, err = addAmounts(total, c.Utxo.Value); err != nil {
			return nil, false, err
		}
	}

	child.VSize = sz.vsize(nil)
	if child.VSize > MaxChildVSize {
		return nil, false, fmt.Errorf("%w: the boost would have %d vB, a TRUC child has at most %d",
			ErrTooLarge, child.VSize, MaxChildVSize)
	}

	packageVSize := p.Parent.VSize + child.VSize

	fee := max(
		feeAtRate(packageVSize, p.TargetFeeRate)-p.Parent.Fee,
		feeAtRate(child.VSize, p.MinRelayFee),
	)

	if p.SiblingFee > 0 {
		fee = max(fee, p.SiblingFee+feeAtRate(child.VSize, p.IncrementalRelayFee))
	}

	if p.ReplacedFee > 0 {
		fee = max(fee, p.ReplacedFee+feeAtRate(packageVSize, p.IncrementalRelayFee)-p.Parent.Fee)
	}

	if fee > p.MaxFee {
		return nil, false, fmt.Errorf("%w: the boost would pay %d sat, the maximum is %d sat", ErrFeeTooHigh, fee, p.MaxFee)
	}

	child.Fee = fee

	change := total - fee
	if change < changeDust {
		return nil, false, nil
	}

	child.Tx.AddTxOut(wire.NewTxOut(change, p.ChangeScript))

	return child, true, nil
}

// rejectDuplicates refuses an outpoint listed twice, whatever the values given with it.
func rejectDuplicates(inputs []Input) error {
	points := make([]wire.OutPoint, len(inputs))
	for i, in := range inputs {
		points[i] = in.Utxo.OutPoint
	}

	slices.SortFunc(points, compareOutPoints)

	for i := 1; i < len(points); i++ {
		if points[i] == points[i-1] {
			return fmt.Errorf("%w: %s", ErrDuplicateUtxo, points[i])
		}
	}

	return nil
}

// ReplacedFee adds up the fees of the transactions a replacement evicts: the batch and every one
// of its descendants in the relayer's mempool (a boost child, a receiver's child). Pass the
// result as ChildParams.ReplacedFee when cancel_b is sent as a package. A negative fee is an
// error, and so is a total above the supply.
func ReplacedFee(fees ...int64) (int64, error) {
	var total int64

	for _, f := range fees {
		if f < 0 {
			return 0, fmt.Errorf("%w: negative fee %d", ErrInvalidParams, f)
		}

		var err error
		if total, err = addAmounts(total, f); err != nil {
			return 0, err
		}
	}

	return total, nil
}

// anchorIndex returns the index of the protocol anchor of a payout or cancel: the last
// pay-to-anchor output. The builders put it right before the tag, after every receiver, so an
// anchor-shaped output a receiver might have sent itself never comes after it. -1 without one.
func anchorIndex(tx *wire.MsgTx) int {
	for i := len(tx.TxOut) - 1; i >= 0; i-- {
		if IsAnchorScript(tx.TxOut[i].PkScript) {
			return i
		}
	}

	return -1
}

// Package is a parent and the child that boosts it, to be submitted together
// (submitpackage) so that the parent is judged by the feerate of both.
type Package struct {
	Parent, Child *wire.MsgTx
}

// NewPackage checks that child is a TRUC transaction that spends the protocol anchor of parent
// (its last P2A output), and
// returns the pair.
func NewPackage(parent, child *wire.MsgTx) (*Package, error) {
	if parent == nil || child == nil {
		return nil, fmt.Errorf("%w: a package needs a parent and a child", ErrInvalidParams)
	}

	if parent.Version != wallet.BatchTxVersion || child.Version != wallet.BatchTxVersion {
		return nil, fmt.Errorf("%w: parent version %d and child version %d, both must be %d",
			ErrInvalidParams, parent.Version, child.Version, wallet.BatchTxVersion)
	}

	hash, anchor := parent.TxHash(), anchorIndex(parent)

	for _, in := range child.TxIn {
		if anchor >= 0 && in.PreviousOutPoint.Hash == hash && int(in.PreviousOutPoint.Index) == anchor {
			return &Package{Parent: parent, Child: child}, nil
		}
	}

	return nil, fmt.Errorf("%w: the child does not spend an anchor of the parent", ErrNoAnchor)
}

// Txs returns the transactions in the order submitpackage requires: the parent, then the child.
func (p *Package) Txs() []*wire.MsgTx {
	return []*wire.MsgTx{p.Parent, p.Child}
}
