package runes

import (
	"errors"
	"fmt"
	"math/big"
	"math/bits"
)

// maxVarintLen is the length of the longest integer of a runestone: 128 bits, 7 in each byte.
const maxVarintLen = 19

var errVarint = errors.New("invalid varint")

// Uint128 is an unsigned 128-bit integer, the type of every number in a runestone. Its values can be
// compared with ==.
type Uint128 struct {
	Hi, Lo uint64
}

// NewUint128 returns v as an Uint128.
func NewUint128(v uint64) Uint128 {
	return Uint128{Lo: v}
}

// Uint64 returns the value and whether it fits 64 bits.
func (u Uint128) Uint64() (uint64, bool) {
	return u.Lo, u.Hi == 0
}

// IsZero tells if the value is 0.
func (u Uint128) IsZero() bool {
	return u == Uint128{}
}

// Cmp returns -1, 0 or 1 when u is less than, equal to or greater than v.
func (u Uint128) Cmp(v Uint128) int {
	switch {
	case u == v:
		return 0
	case u.Hi < v.Hi, u.Hi == v.Hi && u.Lo < v.Lo:
		return -1
	default:
		return 1
	}
}

// Add returns u+v and whether the sum fits 128 bits.
func (u Uint128) Add(v Uint128) (Uint128, bool) {
	lo, carry := bits.Add64(u.Lo, v.Lo, 0)
	hi, carry := bits.Add64(u.Hi, v.Hi, carry)

	return Uint128{Hi: hi, Lo: lo}, carry == 0
}

// Sub returns u-v and whether v is at most u.
func (u Uint128) Sub(v Uint128) (Uint128, bool) {
	lo, borrow := bits.Sub64(u.Lo, v.Lo, 0)
	hi, borrow := bits.Sub64(u.Hi, v.Hi, borrow)

	return Uint128{Hi: hi, Lo: lo}, borrow == 0
}

// Mul returns u*v and whether the product fits 128 bits.
func (u Uint128) Mul(v Uint128) (Uint128, bool) {
	hi, lo := bits.Mul64(u.Lo, v.Lo)
	over1, cross1 := bits.Mul64(u.Hi, v.Lo)
	over2, cross2 := bits.Mul64(u.Lo, v.Hi)

	hi, carry1 := bits.Add64(hi, cross1, 0)
	hi, carry2 := bits.Add64(hi, cross2, 0)
	fits := (u.Hi == 0 || v.Hi == 0) && over1 == 0 && over2 == 0 && carry1 == 0 && carry2 == 0

	return Uint128{Hi: hi, Lo: lo}, fits
}

// quoRem returns u/d and u%d; d must not be 0.
func (u Uint128) quoRem(d uint64) (Uint128, uint64) {
	hi, rem := bits.Div64(0, u.Hi, d)
	lo, rem := bits.Div64(rem, u.Lo, d)

	return Uint128{Hi: hi, Lo: lo}, rem
}

// Big returns the value as a big.Int.
func (u Uint128) Big() *big.Int {
	v := new(big.Int).SetUint64(u.Hi)

	return v.Lsh(v, 64).Or(v, new(big.Int).SetUint64(u.Lo))
}

// String returns the value in decimal.
func (u Uint128) String() string {
	return u.Big().String()
}

// MarshalText implements encoding.TextMarshaler, in decimal.
func (u Uint128) MarshalText() ([]byte, error) {
	return []byte(u.String()), nil
}

// UnmarshalText implements encoding.TextUnmarshaler.
func (u *Uint128) UnmarshalText(text []byte) error {
	var v Uint128

	if len(text) == 0 {
		return errors.New("empty number")
	}

	for _, c := range text {
		if c < '0' || c > '9' {
			return fmt.Errorf("invalid number %q", text)
		}

		product, mulFits := v.Mul(NewUint128(10))
		sum, addFits := product.Add(NewUint128(uint64(c - '0')))

		if !mulFits || !addFits {
			return fmt.Errorf("number %s does not fit 128 bits", text)
		}

		v = sum
	}

	*u = v

	return nil
}

// appendVarint appends u in LEB128: 7 bits in each byte, the lowest first, the high bit set in every
// byte but the last.
func appendVarint(buf []byte, u Uint128) []byte {
	for u.Hi != 0 || u.Lo >= 0x80 {
		buf = append(buf, byte(u.Lo&0x7f)|0x80)
		u = Uint128{Hi: u.Hi >> 7, Lo: u.Lo>>7 | u.Hi<<57}
	}

	return append(buf, byte(u.Lo))
}

// readVarint reads one integer and returns it with its length. Like ord it accepts an integer that is
// not in its shortest form.
func readVarint(buf []byte) (u Uint128, n int, err error) {
	for i, b := range buf {
		// the last byte has room for 2 bits only
		if i == maxVarintLen || i == maxVarintLen-1 && b&0x7c != 0 {
			return Uint128{}, 0, errVarint
		}

		value, shift := uint64(b&0x7f), 7*uint(i)

		// a shift by 64 or more gives 0
		u.Lo |= value << shift
		if shift >= 64 {
			u.Hi |= value << (shift - 64)
		} else {
			u.Hi |= value >> (64 - shift)
		}

		if b&0x80 == 0 {
			return u, i + 1, nil
		}
	}

	return Uint128{}, 0, errVarint
}
