package runes

import (
	"math"
	"math/big"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/common"
)

func TestVarint(t *testing.T) {
	t.Parallel()

	values := make([]Uint128, 0, 2+3*64)
	values = append(values, Uint128{}, maxUint128)

	for shift := range 64 {
		values = append(values, Uint128{Lo: 1 << shift}, Uint128{Hi: 1 << shift}, Uint128{Hi: 1<<shift - 1, Lo: math.MaxUint64})
	}

	for _, value := range values {
		buf := appendVarint(nil, value)
		require.LessOrEqual(t, len(buf), maxVarintLen)

		decoded, n, err := readVarint(append(buf, 0xff))
		require.NoError(t, err)
		require.Equal(t, value, decoded)
		require.Equal(t, len(buf), n)
	}

	long := func(n int, last byte) []byte { return append([]byte(strings.Repeat("\x80", n)), last) }

	decoded, n, err := readVarint(long(18, 0)) // not the shortest form
	require.NoError(t, err)
	require.Equal(t, 19, n)
	require.True(t, decoded.IsZero())

	decoded, _, err = readVarint(long(18, 3))
	require.NoError(t, err)
	require.Equal(t, Uint128{Hi: 3 << 62}, decoded)

	for name, buf := range map[string][]byte{
		"empty": {}, "not terminated": long(5, 0x80), "20 bytes": long(19, 0), "bit 129": long(18, 4), "bit 133": long(18, 64),
	} {
		_, _, err := readVarint(buf)
		require.ErrorIs(t, err, errVarint, name)
	}
}

func TestUint128Arithmetic(t *testing.T) {
	t.Parallel()

	limit := new(big.Int).Lsh(big.NewInt(1), 128)
	random := func() Uint128 {
		// numbers of every length, and those next to a carry
		v := Uint128{Hi: rand.Uint64() >> rand.IntN(65), Lo: rand.Uint64() >> rand.IntN(65)}
		if rand.IntN(4) == 0 {
			v.Lo = math.MaxUint64 - uint64(rand.IntN(3))
		}

		return v
	}

	for range 100_000 {
		a, b := random(), random()

		check := func(got Uint128, fits bool, want *big.Int) {
			require.Equal(t, want.Sign() >= 0 && want.Cmp(limit) < 0, fits, "%s %s", a, b)

			if fits {
				require.Equal(t, want.String(), got.String(), "%s %s", a, b)
			}
		}

		sum, fits := a.Add(b)
		check(sum, fits, new(big.Int).Add(a.Big(), b.Big()))
		diff, fits := a.Sub(b)
		check(diff, fits, new(big.Int).Sub(a.Big(), b.Big()))
		product, fits := a.Mul(b)
		check(product, fits, new(big.Int).Mul(a.Big(), b.Big()))
		require.Equal(t, a.Big().Cmp(b.Big()), a.Cmp(b))

		if b.Lo != 0 {
			quo, rem := a.quoRem(b.Lo)
			wantQuo, wantRem := new(big.Int).QuoRem(a.Big(), new(big.Int).SetUint64(b.Lo), new(big.Int))
			require.Equal(t, wantQuo.String(), quo.String())
			require.Equal(t, wantRem.Uint64(), rem)
		}
	}
}

func TestRuneID(t *testing.T) {
	t.Parallel()

	for _, s := range []string{"0:0", "1:0", "840000:7", "18446744073709551615:4294967295"} {
		id, err := ParseRuneID(s)
		require.NoError(t, err)
		require.Equal(t, s, id.String())
	}

	for _, s := range []string{"", "1", ":", "1:", ":1", "a:1", "1:b", "-1:1", "1:1:1", "0:1", "1:4294967296", "18446744073709551616:0"} {
		_, err := ParseRuneID(s)
		require.ErrorIs(t, err, ErrInvalidRuneID, s)
	}
}

func TestRuneName(t *testing.T) {
	t.Parallel()

	minus := func(n uint64) Rune {
		v, _ := maxUint128.Sub(u(n))

		return Rune(v)
	}

	for name, value := range map[string]Rune{
		"A": Rune(u(0)), "B": Rune(u(1)), "Z": Rune(u(25)), "AA": Rune(u(26)), "AB": Rune(u(27)), "AZ": Rune(u(51)), "BA": Rune(u(52)),
		"AAAAAAAAAAAAA":                Rune(u(99246114928149462)),
		"BCGDENLQRQWDSLRUGSNLBTMFIJAT": minus(2),
		"BCGDENLQRQWDSLRUGSNLBTMFIJAU": minus(1),
		"BCGDENLQRQWDSLRUGSNLBTMFIJAV": minus(0),
	} {
		parsed, err := ParseRune(name)
		require.NoError(t, err)
		require.Equal(t, value, parsed)
		require.Equal(t, name, value.String())
	}

	for _, name := range []string{"", "x", "A B", "A•B", "BCGDENLQRQWDSLRUGSNLBTMFIJAW", "BCGDENLQRQWDSLRUGSNLBTMFIJAVX"} {
		_, err := ParseRune(name)
		require.ErrorIs(t, err, ErrInvalidRuneName, name)
	}
}

func TestSpacedRune(t *testing.T) {
	t.Parallel()

	for in, tc := range map[string]struct {
		name    string
		spacers uint32
		out     string
	}{
		"APEX•FUSION": {name: "APEXFUSION", spacers: 0b1000, out: "APEX•FUSION"},
		"A.B":         {name: "AB", spacers: 1, out: "A•B"},
		"A.B•C":       {name: "ABC", spacers: 0b11, out: "A•B•C"},
		"ABC":         {name: "ABC", out: "ABC"},
	} {
		parsed, err := ParseSpacedRune(in)
		require.NoError(t, err)
		require.Equal(t, tc.name, parsed.Rune.String())
		require.Equal(t, tc.spacers, parsed.Spacers)
		require.Equal(t, tc.out, parsed.String())
	}

	for _, name := range []string{
		"", "•", "•A", "A•", "A••B", "a•b", "A-B", strings.Repeat("A", 29) + "•A", strings.Repeat("A", 40),
	} {
		_, err := ParseSpacedRune(name)
		require.ErrorIs(t, err, ErrInvalidRuneName, name)
	}

	// spacers behind the name are kept by an etching but not shown
	require.Equal(t, "A•B", SpacedRune{Rune: Rune(u(27)), Spacers: 0b111}.String())

	all := SpacedRune{Rune: Rune(maxUint128), Spacers: MaxSpacers}
	parsed, err := ParseSpacedRune(all.String())
	require.NoError(t, err)
	require.Equal(t, all, parsed)
}

func TestTextEncoding(t *testing.T) {
	t.Parallel()

	for _, text := range []string{"0", "1", "18446744073709551616", "340282366920938463463374607431768211455"} {
		var n Uint128

		require.NoError(t, n.UnmarshalText([]byte(text)))

		got, err := n.MarshalText()
		require.NoError(t, err)
		require.Equal(t, text, string(got))
	}

	for _, text := range []string{"", "-1", "+1", "1.0", "0x1", " 1", "340282366920938463463374607431768211456"} {
		var n Uint128

		require.Error(t, n.UnmarshalText([]byte(text)), text)
	}

	var id RuneID

	require.NoError(t, id.UnmarshalText([]byte("840000:3")))
	require.Equal(t, RuneID{Block: 840_000, Tx: 3}, id)
	require.Error(t, id.UnmarshalText([]byte("840000")))
}

// The values are those of ord's tests.
func TestMinimumRune(t *testing.T) {
	t.Parallel()

	const start, interval = 840_000, 17_500

	for _, tc := range []struct {
		network common.Network
		height  uint64
		want    string
	}{
		{common.NetworkMainnet, 0, "AAAAAAAAAAAAA"},
		{common.NetworkMainnet, start - 1, "AAAAAAAAAAAAA"},
		{common.NetworkMainnet, start, "ZZYZXBRKWXVA"},
		{common.NetworkMainnet, start + 1, "ZZXZUDIVTVQA"},
		{common.NetworkMainnet, start + interval - 1, "AAAAAAAAAAAA"},
		{common.NetworkMainnet, start + interval, "ZZYZXBRKWXV"},
		{common.NetworkMainnet, start + interval + 1, "ZZXZUDIVTVQ"},
		{common.NetworkMainnet, start + 2*interval - 1, "AAAAAAAAAAA"},
		{common.NetworkMainnet, start + 3*interval, "ZZYZXBRKX"},
		{common.NetworkMainnet, start + 4*interval - 1, "AAAAAAAAA"},
		{common.NetworkMainnet, start + 4*interval + 1, "ZZXZUDIW"},
		{common.NetworkMainnet, start + 12*interval - 1, "A"},
		{common.NetworkMainnet, start + 100*interval, "A"},
		{common.NetworkRegtest, 0, "ZZYZXBRKWXVA"},
		{common.NetworkSignet, interval - 1, "AAAAAAAAAAAA"},
	} {
		require.Equal(t, tc.want, MinimumRune(tc.network, tc.height).String(), "%s %d", tc.network, tc.height)
	}
}

func TestReservedRunesAndCommitment(t *testing.T) {
	t.Parallel()

	first, err := ParseRune("AAAAAAAAAAAAAAAAAAAAAAAAAAA")
	require.NoError(t, err)
	require.True(t, first.IsReserved())

	last, _ := Uint128(first).Sub(NewUint128(1))
	require.False(t, Rune(last).IsReserved())

	for n, want := range map[uint64][]byte{0: {}, 1: {1}, 255: {255}, 256: {0, 1}, 65_536: {0, 0, 1}} {
		require.Equal(t, want, Rune(NewUint128(n)).Commitment())
	}
}
