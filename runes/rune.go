package runes

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"strconv"
	"strings"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/common"
)

const (
	// maxNameLen is the length of the name of the largest Rune.
	maxNameLen = 28
	spacer     = '•'
)

var (
	// ErrInvalidRuneID is returned for a rune id that cannot exist or cannot be parsed.
	ErrInvalidRuneID = errors.New("invalid rune id")
	// ErrInvalidRuneName is returned for a rune name that cannot be parsed.
	ErrInvalidRuneName = errors.New("invalid rune name")
)

// RuneID identifies a rune by the place of the transaction that etched it. In an edict the zero value
// means the rune that is etched by the same transaction.
type RuneID struct {
	Block uint64
	Tx    uint32
}

// ParseRuneID parses the form "block:tx".
func ParseRuneID(s string) (RuneID, error) {
	blockStr, txStr, found := strings.Cut(s, ":")
	if !found {
		return RuneID{}, fmt.Errorf("%w: %q is not block:tx", ErrInvalidRuneID, s)
	}

	block, err := strconv.ParseUint(blockStr, 10, 64)
	if err != nil {
		return RuneID{}, fmt.Errorf("%w: block: %w", ErrInvalidRuneID, err)
	}

	tx, err := strconv.ParseUint(txStr, 10, 32)
	if err != nil {
		return RuneID{}, fmt.Errorf("%w: transaction: %w", ErrInvalidRuneID, err)
	}

	id := RuneID{Block: block, Tx: uint32(tx)}
	if !id.valid() {
		return RuneID{}, fmt.Errorf("%w: %s", ErrInvalidRuneID, s)
	}

	return id, nil
}

// String returns the form "block:tx".
func (id RuneID) String() string {
	return fmt.Sprintf("%d:%d", id.Block, id.Tx)
}

// MarshalText implements encoding.TextMarshaler, in the form "block:tx".
func (id RuneID) MarshalText() ([]byte, error) {
	return []byte(id.String()), nil
}

// UnmarshalText implements encoding.TextUnmarshaler.
func (id *RuneID) UnmarshalText(text []byte) error {
	parsed, err := ParseRuneID(string(text))
	if err != nil {
		return err
	}

	*id = parsed

	return nil
}

// Compare orders ids by block, then by transaction.
func (id RuneID) Compare(other RuneID) int {
	return cmp.Or(cmp.Compare(id.Block, other.Block), cmp.Compare(id.Tx, other.Tx))
}

func (id RuneID) valid() bool {
	return id.Block != 0 || id.Tx == 0
}

// runeIDFrom returns the id with the given numbers and whether there can be one.
func runeIDFrom(block, tx Uint128) (RuneID, bool) {
	b, blockFits := block.Uint64()
	t, txFits := toUint32(tx)
	id := RuneID{Block: b, Tx: t}

	return id, blockFits && txFits && id.valid()
}

// next returns the id that follows id in a list of edicts, where ids are written as differences.
func (id RuneID) next(block, tx Uint128) (RuneID, bool) {
	if block.IsZero() {
		sum, fits := tx.Add(NewUint128(uint64(id.Tx)))
		if !fits {
			return RuneID{}, false
		}

		tx = sum
	}

	sum, fits := block.Add(NewUint128(id.Block))
	if !fits {
		return RuneID{}, false
	}

	return runeIDFrom(sum, tx)
}

// delta is the inverse of next; to must not be before id.
func (id RuneID) delta(to RuneID) (block, tx uint64) {
	if to.Block == id.Block {
		return 0, uint64(to.Tx - id.Tx)
	}

	return to.Block - id.Block, uint64(to.Tx)
}

func toUint32(u Uint128) (uint32, bool) {
	if u.Hi != 0 || u.Lo > math.MaxUint32 {
		return 0, false
	}

	return uint32(u.Lo), true
}

// Rune is the name of a rune as a number: A is 0, Z is 25, AA is 26.
type Rune Uint128

// ParseRune parses a name of the letters A to Z, without spacers.
func ParseRune(name string) (Rune, error) {
	if name == "" {
		return Rune{}, fmt.Errorf("%w: empty", ErrInvalidRuneName)
	}

	var n Uint128

	for i, c := range name {
		if c < 'A' || c > 'Z' {
			return Rune{}, fmt.Errorf("%w: character %q", ErrInvalidRuneName, c)
		}

		addFits := true
		if i > 0 {
			n, addFits = n.Add(NewUint128(1))
		}

		product, mulFits := n.Mul(NewUint128(26))
		sum, sumFits := product.Add(NewUint128(uint64(c - 'A')))

		if !addFits || !mulFits || !sumFits {
			return Rune{}, fmt.Errorf("%w: %s is out of range", ErrInvalidRuneName, name)
		}

		n = sum
	}

	return Rune(n), nil
}

// String returns the name without spacers.
func (r Rune) String() string {
	var (
		name [maxNameLen]byte
		n    = Uint128(r)
		i    = len(name)
	)

	for {
		quo, rem := n.quoRem(26)
		i--
		name[i] = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"[rem]

		if quo.IsZero() {
			return string(name[i:])
		}

		n, _ = quo.Sub(NewUint128(1))
	}
}

// SpacedRune is a name with the places of its spacers: bit n is the one after letter n, from 0.
type SpacedRune struct {
	Rune    Rune
	Spacers uint32
}

// ParseSpacedRune parses a name whose letters may have one spacer, • or a dot, between them.
func ParseSpacedRune(s string) (SpacedRune, error) {
	var (
		name    strings.Builder
		spacers uint32
	)

	for _, c := range s {
		if c != spacer && c != '.' {
			name.WriteRune(c)

			continue
		}

		if name.Len() == 0 || name.Len() > maxNameLen {
			return SpacedRune{}, fmt.Errorf("%w: misplaced spacer in %q", ErrInvalidRuneName, s)
		}

		flag := uint32(1) << (name.Len() - 1)
		if spacers&flag != 0 {
			return SpacedRune{}, fmt.Errorf("%w: double spacer in %q", ErrInvalidRuneName, s)
		}

		spacers |= flag
	}

	r, err := ParseRune(name.String())
	if err != nil {
		return SpacedRune{}, err
	}

	if bits.Len32(spacers) >= name.Len() {
		return SpacedRune{}, fmt.Errorf("%w: trailing spacer in %q", ErrInvalidRuneName, s)
	}

	return SpacedRune{Rune: r, Spacers: spacers}, nil
}

// String returns the name with its spacers. Spacers after the last letter are not shown.
func (s SpacedRune) String() string {
	var (
		out  strings.Builder
		name = s.Rune.String()
	)

	for i := range len(name) {
		out.WriteByte(name[i])

		if i < len(name)-1 && s.Spacers&(1<<i) != 0 {
			out.WriteRune(spacer)
		}
	}

	return out.String()
}

const (
	// unlockedLetters is the length of the names that unlock in the first unlockInterval blocks with
	// runes, longer ones being free from the start; then come those with one letter less, and so on.
	unlockedLetters = 12
	unlockInterval  = halvingInterval / 12
	halvingInterval = 210_000
	// mainnetFirstHeight is the first block of mainnet with runes.
	mainnetFirstHeight = 4 * halvingInterval
)

// firstOf returns the first name with one letter more than n.
func firstOf(n int) Rune {
	r, _ := ParseRune(strings.Repeat("A", n+1)) // at most 13 letters: always in range

	return r
}

// MinimumRune returns the lowest name that a transaction of the block at height can etch: names below it,
// which are the shorter ones, are still locked.
func MinimumRune(network common.Network, height uint64) Rune {
	var first uint64
	if network == common.NetworkMainnet {
		first = mainnetFirstHeight
	}

	offset := height + 1

	switch {
	case offset < first:
		return firstOf(unlockedLetters)
	case offset >= first+halvingInterval:
		return Rune{}
	}

	progress := offset - first
	length := unlockedLetters - int(progress/unlockInterval) //nolint:gosec // at most 12

	start, end := Uint128(firstOf(length)), Uint128(firstOf(length-1))

	// the names of one length are unlocked evenly, from the last to the first; these are far below 128 bits
	span, _ := start.Sub(end)
	unlocked, _ := span.Mul(NewUint128(progress % unlockInterval))
	unlocked, _ = unlocked.quoRem(unlockInterval)
	minimum, _ := start.Sub(unlocked)

	return Rune(minimum)
}

// IsReserved tells whether the name is one of those that runes without a chosen name get.
func (r Rune) IsReserved() bool {
	first, _ := ParseRune("AAAAAAAAAAAAAAAAAAAAAAAAAAA")

	return Uint128(r).Cmp(Uint128(first)) >= 0
}

// Commitment returns the bytes that the tapscript of an input has to push for the etching of the name to
// be accepted. The output that the input spends must be a P2TR one with CommitConfirmations.
func (r Rune) Commitment() []byte {
	raw := binary.LittleEndian.AppendUint64(binary.LittleEndian.AppendUint64(nil, r.Lo), r.Hi)

	return bytes.TrimRight(raw, "\x00")
}

// CommitConfirmations is how many confirmations the output with the commitment to a name needs, the block
// of the etching included.
const CommitConfirmations = 6
