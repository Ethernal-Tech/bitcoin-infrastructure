package runes

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"unicode/utf8"

	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// The tags of the fields of a runestone. An unknown even tag makes a cenotaph, an unknown odd one is
// ignored.
const (
	tagBody         = 0
	tagDivisibility = 1
	tagFlags        = 2
	tagSpacers      = 3
	tagRune         = 4
	tagSymbol       = 5
	tagPremine      = 6
	tagCap          = 8
	tagAmount       = 10
	tagHeightStart  = 12
	tagHeightEnd    = 14
	tagOffsetStart  = 16
	tagOffsetEnd    = 18
	tagMint         = 20
	tagPointer      = 22
)

const (
	flagEtching = 1 << 0
	flagTerms   = 1 << 1
	flagTurbo   = 1 << 2
)

const (
	// MaxDivisibility is the largest number of decimal places of a rune.
	MaxDivisibility = 38
	// MaxSpacers has a spacer at every place of the longest name.
	MaxSpacers = 1<<(maxNameLen-1) - 1

	// protocolOpcode follows OP_RETURN in the output script of a runestone.
	protocolOpcode = txscript.OP_13
)

// ErrInvalidRunestone is returned when a runestone cannot be encoded: ord would read it as a cenotaph
// or without one of its fields.
var ErrInvalidRunestone = errors.New("invalid runestone")

// Edict moves an amount of a rune to an output.
type Edict struct {
	ID RuneID
	// Amount is reduced to what is not allocated yet; 0 means all of that.
	Amount Uint128
	// Output is the index of the output. The number of outputs means every output that is not an
	// OP_RETURN: each gets Amount, or an equal part when Amount is 0.
	Output uint32
}

// Terms are the conditions under which anyone can mint a rune.
type Terms struct {
	Amount, Cap            *Uint128
	HeightStart, HeightEnd *uint64
	OffsetStart, OffsetEnd *uint64
}

// Etching creates a rune. A nil field is not set.
type Etching struct {
	Divisibility *uint8
	Premine      *Uint128
	Rune         *Rune
	Spacers      *uint32
	Symbol       *rune
	Terms        *Terms
	Turbo        bool
}

// supply returns the largest supply and whether it fits 128 bits.
func (e *Etching) supply() (Uint128, bool) {
	var minted Uint128

	if e.Terms != nil {
		var fits bool
		if minted, fits = orZero(e.Terms.Cap).Mul(orZero(e.Terms.Amount)); !fits {
			return Uint128{}, false
		}
	}

	return minted.Add(orZero(e.Premine))
}

func orZero(u *Uint128) Uint128 {
	if u == nil {
		return Uint128{}
	}

	return *u
}

// Runestone is a valid message of the protocol.
type Runestone struct {
	Edicts  []Edict
	Etching *Etching
	Mint    *RuneID
	// Pointer is the output that receives what the edicts leave. When nil it is the first output that
	// is not an OP_RETURN.
	Pointer *uint32
}

// Script returns the output script of the runestone. Edicts are written in the order of their rune
// ids; those of one rune keep their order.
//
// Whether the outputs of the edicts and the pointer exist depends on the transaction: check the
// finished transaction with Simulate.
func (r *Runestone) Script() ([]byte, error) {
	payload, err := r.payload()
	if err != nil {
		return nil, err
	}

	script := []byte{txscript.OP_RETURN, protocolOpcode}

	switch n := len(payload); {
	case n == 0:
		return script, nil
	case n <= txscript.OP_DATA_75:
		script = append(script, byte(n))
	case n <= math.MaxUint8:
		script = append(script, txscript.OP_PUSHDATA1, byte(n))
	case n <= math.MaxUint16:
		script = binary.LittleEndian.AppendUint16(append(script, txscript.OP_PUSHDATA2), uint16(n))
	default:
		//nolint:gosec // far more than a block can hold would be needed
		script = binary.LittleEndian.AppendUint32(append(script, txscript.OP_PUSHDATA4), uint32(n))
	}

	return append(script, payload...), nil
}

// OutputSize returns the bytes that the output of the runestone adds to a transaction.
func (r *Runestone) OutputSize() (int, error) {
	script, err := r.Script()
	if err != nil {
		return 0, err
	}

	return wire.NewTxOut(0, script).SerializeSize(), nil
}

func (r *Runestone) payload() ([]byte, error) {
	var buf []byte

	if r.Etching != nil {
		var err error
		if buf, err = r.Etching.append(buf); err != nil {
			return nil, err
		}
	}

	if r.Mint != nil {
		if !r.Mint.valid() {
			return nil, fmt.Errorf("%w: mint of %s", ErrInvalidRunestone, r.Mint)
		}

		buf = appendField(buf, tagMint, NewUint128(r.Mint.Block))
		buf = appendField(buf, tagMint, NewUint128(uint64(r.Mint.Tx)))
	}

	buf = appendUint(buf, tagPointer, r.Pointer)

	if len(r.Edicts) == 0 {
		return buf, nil
	}

	buf = append(buf, tagBody)
	edicts := slices.Clone(r.Edicts)
	slices.SortStableFunc(edicts, func(a, b Edict) int { return a.ID.Compare(b.ID) })

	var previous RuneID

	for _, edict := range edicts {
		if !edict.ID.valid() {
			return nil, fmt.Errorf("%w: edict of %s", ErrInvalidRunestone, edict.ID)
		}

		block, tx := previous.delta(edict.ID)
		buf = appendVarint(buf, NewUint128(block))
		buf = appendVarint(buf, NewUint128(tx))
		buf = appendVarint(buf, edict.Amount)
		buf = appendVarint(buf, NewUint128(uint64(edict.Output)))
		previous = edict.ID
	}

	return buf, nil
}

func (e *Etching) append(buf []byte) ([]byte, error) {
	switch _, fits := e.supply(); {
	case !fits:
		return nil, fmt.Errorf("%w: the supply does not fit 128 bits", ErrInvalidRunestone)
	case e.Divisibility != nil && *e.Divisibility > MaxDivisibility:
		return nil, fmt.Errorf("%w: divisibility %d", ErrInvalidRunestone, *e.Divisibility)
	case e.Spacers != nil && *e.Spacers > MaxSpacers:
		return nil, fmt.Errorf("%w: spacers %#x", ErrInvalidRunestone, *e.Spacers)
	case e.Symbol != nil && !utf8.ValidRune(*e.Symbol):
		return nil, fmt.Errorf("%w: symbol %#x", ErrInvalidRunestone, *e.Symbol)
	}

	flags := uint64(flagEtching)
	if e.Terms != nil {
		flags |= flagTerms
	}

	if e.Turbo {
		flags |= flagTurbo
	}

	buf = appendField(buf, tagFlags, NewUint128(flags))
	buf = appendUint128(buf, tagRune, (*Uint128)(e.Rune))
	buf = appendUint(buf, tagDivisibility, e.Divisibility)
	buf = appendUint(buf, tagSpacers, e.Spacers)

	if e.Symbol != nil {
		buf = appendField(buf, tagSymbol, NewUint128(uint64(*e.Symbol))) //nolint:gosec // a valid rune is not negative
	}

	buf = appendUint128(buf, tagPremine, e.Premine)

	if t := e.Terms; t != nil {
		buf = appendUint128(buf, tagAmount, t.Amount)
		buf = appendUint128(buf, tagCap, t.Cap)
		buf = appendUint(buf, tagHeightStart, t.HeightStart)
		buf = appendUint(buf, tagHeightEnd, t.HeightEnd)
		buf = appendUint(buf, tagOffsetStart, t.OffsetStart)
		buf = appendUint(buf, tagOffsetEnd, t.OffsetEnd)
	}

	return buf, nil
}

func appendField(buf []byte, tag byte, value Uint128) []byte {
	return appendVarint(append(buf, tag), value)
}

func appendUint128(buf []byte, tag byte, value *Uint128) []byte {
	if value == nil {
		return buf
	}

	return appendField(buf, tag, *value)
}

func appendUint[T uint8 | uint32 | uint64](buf []byte, tag byte, value *T) []byte {
	if value == nil {
		return buf
	}

	return appendField(buf, tag, NewUint128(uint64(*value)))
}
