// Package etching builds the two transactions that create a rune with a fixed supply. The commit pays an
// address whose script contains the name of the rune, so that nobody else can take the name when the
// second transaction becomes public. The reveal spends it, at the earliest when it has
// runes.CommitConfirmations, and etches the rune with the whole supply at the bridging address.
//
// An etching cannot be repeated or repaired: one that ord reads as a cenotaph creates a rune with no
// supply, and the name is lost. Check runs the rules of ord on the finished transaction. It cannot tell
// whether the name is still free: ask ord.
package etching

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"unicode/utf8"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/runes"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
)

const (
	txVersion = 2
	// rbfSequence lets the reveal be replaced by one with a higher fee.
	rbfSequence = wire.MaxTxInSequenceNum - 2

	// The outputs of the reveal.
	premineOutput = 0
)

var (
	// ErrInvalidConfig means that the rune cannot be etched as configured.
	ErrInvalidConfig = errors.New("invalid etching config")
	// ErrUnsafeEtching means that the transaction must not be broadcast: it would not create the rune with
	// the supply at the bridging address.
	ErrUnsafeEtching = errors.New("the etching would fail")
)

// Config is the rune to etch. Nobody can mint more of it.
type Config struct {
	Network common.Network `json:"network"`
	// Name has letters from A to Z, with spacers (• or a dot) between them.
	Name string `json:"name"`
	// Symbol is one character.
	Symbol       string `json:"symbol"`
	Divisibility uint8  `json:"divisibility"`
	// Premine is the whole supply in base units.
	Premine         runes.Uint128 `json:"premine"`
	BridgingAddress string        `json:"bridgingAddress"`
}

// Etcher builds the transactions of one etching.
type Etcher struct {
	config  Config
	key     *btcec.PrivateKey
	etching runes.Etching
	// bridging is the script that gets the supply, commit the one that the commit pays.
	bridging, commit []byte
	leaf             txscript.TapLeaf
	control          []byte
	runestone        []byte
}

// New checks the config. The key signs the reveal and is not needed after it. Whoever has it can take the
// satoshis of the commit, and the commit cannot be spent without it.
func New(config Config, key *btcec.PrivateKey) (*Etcher, error) {
	name, err := runes.ParseSpacedRune(config.Name)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}

	symbol, size := utf8.DecodeRuneInString(config.Symbol)

	// a commitment of one byte could not be told from an opcode; such names unlock last
	switch commitment := name.Rune.Commitment(); {
	case name.Rune.IsReserved() || len(commitment) < 2:
		return nil, fmt.Errorf("%w: the name %s cannot be used", ErrInvalidConfig, config.Name)
	case symbol == utf8.RuneError || size != len(config.Symbol):
		return nil, fmt.Errorf("%w: the symbol %q is not one character", ErrInvalidConfig, config.Symbol)
	case config.Premine.IsZero():
		return nil, fmt.Errorf("%w: no premine", ErrInvalidConfig)
	}

	bridging, err := wallet.PkScriptFromAddress(config.BridgingAddress, config.Network)
	if err != nil {
		return nil, fmt.Errorf("%w: bridging address: %w", ErrInvalidConfig, err)
	}

	if !txscript.IsPayToTaproot(bridging) {
		return nil, fmt.Errorf("%w: the bridging address is not a P2TR one", ErrInvalidConfig)
	}

	e := &Etcher{config: config, key: key, bridging: bridging, etching: runes.Etching{
		Rune: &name.Rune, Symbol: &symbol, Divisibility: &config.Divisibility, Premine: &config.Premine,
	}}

	if name.Spacers != 0 {
		e.etching.Spacers = &name.Spacers
	}

	pointer := uint32(premineOutput)

	if e.runestone, err = (&runes.Runestone{Etching: &e.etching, Pointer: &pointer}).Script(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}

	return e, e.buildCommit(name.Rune.Commitment())
}

func (e *Etcher) buildCommit(commitment []byte) error {
	script, err := txscript.NewScriptBuilder().
		AddData(commitment).AddOp(txscript.OP_DROP).
		AddData(schnorr.SerializePubKey(e.key.PubKey())).AddOp(txscript.OP_CHECKSIG).
		Script()
	if err != nil {
		return fmt.Errorf("commit script: %w", err)
	}

	e.leaf = txscript.NewBaseTapLeaf(script)
	tree := txscript.AssembleTaprootScriptTree(e.leaf)
	root := tree.RootNode.TapHash()

	if e.commit, err = txscript.PayToTaprootScript(txscript.ComputeTaprootOutputKey(e.key.PubKey(), root[:])); err != nil {
		return fmt.Errorf("commit script: %w", err)
	}

	control := tree.LeafMerkleProofs[0].ToControlBlock(e.key.PubKey())

	if e.control, err = control.ToBytes(); err != nil {
		return fmt.Errorf("control block: %w", err)
	}

	return nil
}

// CommitAddress returns the address that the commit pays.
func (e *Etcher) CommitAddress() (string, error) {
	params, err := e.config.Network.Params()
	if err != nil {
		return "", err
	}

	addr, err := address.NewAddressTaproot(e.commit[2:], params)
	if err != nil {
		return "", fmt.Errorf("commit address: %w", err)
	}

	return addr.EncodeAddress(), nil
}

// IsCommit tells whether the output pays the commit address.
func (e *Etcher) IsCommit(out *wire.TxOut) bool {
	return bytes.Equal(out.PkScript, e.commit)
}

// CommitValue returns the satoshis that the commit output needs for a reveal at the fee rate.
func (e *Etcher) CommitValue(rate provider.FeeRate) (int64, error) {
	reveal, err := e.sign(wire.OutPoint{}, math.MaxInt32, txbuilder.RunePostage)
	if err != nil {
		return 0, err
	}

	fee, err := feeFor(reveal, rate)
	if err != nil {
		return 0, err
	}

	return txbuilder.RunePostage + fee, nil
}

// Reveal builds and signs the transaction that etches the rune, from the commit output with the given
// value. What the fee leaves goes to the bridging address together with the supply.
func (e *Etcher) Reveal(commit wire.OutPoint, value int64, rate provider.FeeRate) (*wire.MsgTx, error) {
	need, err := e.CommitValue(rate)
	if err != nil {
		return nil, err
	}

	if value < need {
		return nil, fmt.Errorf("%w: the commit output has %d sat, the reveal at %v sat/vB needs %d",
			txbuilder.ErrInsufficientFunds, value, float64(rate), need)
	}

	return e.sign(commit, value, value-need+txbuilder.RunePostage)
}

func (e *Etcher) sign(commit wire.OutPoint, value, bridgingValue int64) (*wire.MsgTx, error) {
	tx := wire.NewMsgTx(txVersion)
	tx.AddTxIn(&wire.TxIn{PreviousOutPoint: commit, Sequence: rbfSequence})
	tx.AddTxOut(wire.NewTxOut(bridgingValue, e.bridging))
	tx.AddTxOut(wire.NewTxOut(0, e.runestone))

	hashes := txscript.NewTxSigHashes(tx, txscript.NewCannedPrevOutputFetcher(e.commit, value))

	signature, err := txscript.RawTxInTapscriptSignature(
		tx, hashes, 0, value, e.commit, e.leaf, txscript.SigHashDefault, e.key)
	if err != nil {
		return nil, fmt.Errorf("sign the reveal: %w", err)
	}

	tx.TxIn[0].Witness = wire.TxWitness{signature, e.leaf.Script, e.control}

	return tx, nil
}

func feeFor(tx *wire.MsgTx, rate provider.FeeRate) (int64, error) {
	if !(rate >= txbuilder.MinFeeRate && rate <= provider.DefaultMaxFeeRate) { // refuses NaN too
		return 0, fmt.Errorf("fee rate %v sat/vB is outside %v..%v", float64(rate),
			float64(txbuilder.MinFeeRate), float64(provider.DefaultMaxFeeRate))
	}

	vsize := (3*tx.SerializeSizeStripped() + tx.SerializeSize() + 3) / 4

	return int64(math.Ceil(float64(vsize) * float64(rate))), nil
}

// Check decodes the reveal the way ord does and returns an error that wraps ErrUnsafeEtching unless it
// creates the rune of the config, when mined in the block at height, with the whole supply at the
// bridging address. commit is the output that it spends and commitHeight the block of that output.
func (e *Etcher) Check(tx *wire.MsgTx, commit *wire.TxOut, commitHeight, height int64) error {
	unsafe := func(format string, args ...any) error {
		return errors.Join(ErrUnsafeEtching, fmt.Errorf(format, args...))
	}

	stone, cenotaph := runes.Decipher(tx)

	switch {
	case cenotaph != nil:
		return unsafe("the runestone is a cenotaph: %s", cenotaph.Flaw)
	case stone == nil || stone.Etching == nil:
		return unsafe("the transaction does not etch a rune")
	case !sameEtching(stone.Etching, &e.etching):
		return unsafe("the transaction etches another rune: %+v", stone.Etching)
	case len(stone.Edicts) > 0 || stone.Mint != nil:
		return unsafe("the runestone has edicts or a mint")
	}

	if minimum := runes.MinimumRune(e.config.Network, uint64(max(height, 0))); runes.Uint128(*e.etching.Rune).
		Cmp(runes.Uint128(minimum)) < 0 {
		return unsafe("the name %s is still locked at height %d, the first free one is %s", e.config.Name, height, minimum)
	}

	if confirmations := height - commitHeight + 1; confirmations < runes.CommitConfirmations {
		return unsafe("the commit has %d confirmations at height %d, %d are needed", confirmations, height,
			runes.CommitConfirmations)
	}

	if err := e.checkCommitment(tx, commit); err != nil {
		return unsafe("%w", err)
	}

	id := runes.RuneID{Block: uint64(max(height, 1)), Tx: 1}

	result, err := runes.Simulate(tx, nil, runes.ChainEffects{Etched: &id})
	if err != nil {
		return unsafe("%w", err)
	}

	if !bytes.Equal(tx.TxOut[premineOutput].PkScript, e.bridging) ||
		result.Outputs[premineOutput][id] != e.config.Premine || len(result.Burned) > 0 {
		return unsafe("the supply does not go to the bridging address")
	}

	return nil
}

// checkCommitment checks that the input shows the name from a P2TR output, and that the witness is valid.
func (e *Etcher) checkCommitment(tx *wire.MsgTx, commit *wire.TxOut) error {
	if len(tx.TxIn) != 1 || len(tx.TxIn[0].Witness) != 3 {
		return errors.New("the transaction does not have one input with a script")
	}

	if !txscript.IsPayToTaproot(commit.PkScript) {
		return errors.New("the commit output is not a P2TR one")
	}

	found := false

	tokens := txscript.MakeScriptTokenizer(0, tx.TxIn[0].Witness[1])
	for tokens.Next() {
		found = found || bytes.Equal(tokens.Data(), e.etching.Rune.Commitment())
	}

	if !found {
		return errors.New("the script does not have the commitment to the name")
	}

	fetcher := txscript.NewCannedPrevOutputFetcher(commit.PkScript, commit.Value)

	engine, err := txscript.NewEngine(commit.PkScript, tx, 0, txscript.StandardVerifyFlags, nil,
		txscript.NewTxSigHashes(tx, fetcher), commit.Value, fetcher)
	if err != nil {
		return fmt.Errorf("verify the witness: %w", err)
	}

	if err := engine.Execute(); err != nil {
		return fmt.Errorf("verify the witness: %w", err)
	}

	return nil
}

func sameEtching(a, b *runes.Etching) bool {
	return equal(a.Rune, b.Rune) && equal(a.Spacers, b.Spacers) && equal(a.Symbol, b.Symbol) &&
		equal(a.Premine, b.Premine) && value(a.Divisibility) == value(b.Divisibility) &&
		a.Terms == nil && !a.Turbo
}

func equal[T comparable](a, b *T) bool {
	return (a == nil) == (b == nil) && value(a) == value(b)
}

func value[T any](p *T) (v T) {
	if p != nil {
		v = *p
	}

	return v
}
