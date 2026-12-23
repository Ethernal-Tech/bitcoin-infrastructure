package runes

import (
	"math"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// The cases of this file are those of the unit tests of ord (crates/ordinals/src/runestone.rs).

var maxUint128 = Uint128{Hi: math.MaxUint64, Lo: math.MaxUint64}

func u(v uint64) Uint128 { return NewUint128(v) }

func ptr[T any](v T) *T { return &v }

func ints(values ...uint64) []Uint128 {
	result := make([]Uint128, len(values))
	for i, v := range values {
		result[i] = u(v)
	}

	return result
}

func payloadOf(integers ...Uint128) []byte {
	var buf []byte
	for _, integer := range integers {
		buf = appendVarint(buf, integer)
	}

	return buf
}

// push returns a direct push of data, also where a script builder would use an opcode.
func push(data ...byte) []byte {
	return append([]byte{byte(len(data))}, data...)
}

func stoneScript(parts ...[]byte) []byte {
	return slices.Concat([]byte{txscript.OP_RETURN, txscript.OP_13}, slices.Concat(parts...))
}

func txWith(scripts ...[]byte) *wire.MsgTx {
	tx := wire.NewMsgTx(2)
	for _, script := range scripts {
		tx.AddTxOut(wire.NewTxOut(0, script))
	}

	return tx
}

func TestDecipherNoRunestone(t *testing.T) {
	t.Parallel()

	for name, scripts := range map[string][][]byte{
		"no outputs":               {},
		"malformed first opcode":   {{txscript.OP_DATA_4}},
		"not an OP_RETURN":         {{txscript.OP_0}},
		"bare OP_RETURN":           {{txscript.OP_RETURN}},
		"other OP_RETURN":          {append([]byte{txscript.OP_RETURN}, push([]byte("FOOO")...)...)},
		"malformed second opcode":  {{txscript.OP_RETURN, txscript.OP_DATA_9, txscript.OP_13, txscript.OP_DATA_4}},
		"protocol opcode not next": {{txscript.OP_RETURN, txscript.OP_0, txscript.OP_13}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			stone, cenotaph := Decipher(txWith(scripts...))
			require.Nil(t, stone)
			require.Nil(t, cenotaph)
		})
	}
}

func TestDecipherScript(t *testing.T) {
	t.Parallel()

	one := Runestone{Edicts: []Edict{{ID: RuneID{1, 1}, Amount: u(2)}}}
	valid := stoneScript(push(0, 1, 1, 2, 0))
	big := payloadOf(append(ints(tagBody), slices.Repeat(ints(0, 0, 0, 0), 80)...)...)

	for name, tc := range map[string]struct {
		scripts [][]byte
		stone   *Runestone
		flaw    Flaw
	}{
		"empty":                   {scripts: [][]byte{stoneScript()}, stone: &Runestone{}},
		"in the second output":    {scripts: [][]byte{{}, valid}, stone: &one},
		"after another OP_RETURN": {scripts: [][]byte{append([]byte{txscript.OP_RETURN}, push([]byte("FOO")...)...), valid}, stone: &one},
		"after an invalid script": {
			scripts: [][]byte{{txscript.OP_RETURN, txscript.OP_DATA_9, txscript.OP_13, txscript.OP_DATA_4}, valid}, stone: &one,
		},
		"pushes are concatenated": {
			scripts: [][]byte{stoneScript(push(0), push(1), push(1), push(2), push(0))}, stone: &one,
		},
		"every kind of push": {
			scripts: [][]byte{stoneScript(
				[]byte{txscript.OP_PUSHDATA1, 1, 0}, []byte{txscript.OP_PUSHDATA2, 1, 0, 1},
				[]byte{txscript.OP_PUSHDATA4, 1, 0, 0, 0, 1}, []byte{txscript.OP_0}, push(2, 0),
			)},
			stone: &one,
		},
		"long push": {
			scripts: [][]byte{stoneScript([]byte{txscript.OP_PUSHDATA2, byte(len(big)), byte(len(big) >> 8)}, big)},
			stone:   &Runestone{Edicts: make([]Edict, 80)},
		},
		// only the first runestone counts, also when it is a cenotaph
		"other opcode":     {scripts: [][]byte{stoneScript([]byte{txscript.OP_VERIFY}, push(0)), valid}, flaw: FlawOpcode},
		"number opcode":    {scripts: [][]byte{stoneScript([]byte{txscript.OP_1})}, flaw: FlawOpcode},
		"OP_1NEGATE":       {scripts: [][]byte{stoneScript([]byte{txscript.OP_1NEGATE})}, flaw: FlawOpcode},
		"truncated push":   {scripts: [][]byte{stoneScript([]byte{txscript.OP_DATA_4})}, flaw: FlawInvalidScript},
		"truncated varint": {scripts: [][]byte{stoneScript(push(128))}, flaw: FlawVarint},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			stone, cenotaph := Decipher(txWith(tc.scripts...))
			require.Equal(t, tc.stone, stone)

			if tc.flaw == "" {
				require.Nil(t, cenotaph)
			} else {
				require.Equal(t, &Cenotaph{Flaw: tc.flaw}, cenotaph)
			}
		})
	}
}

func TestDecipherMessage(t *testing.T) {
	t.Parallel()

	const etchingWithTerms = flagEtching | flagTerms

	var (
		edict  = ints(tagBody, 1, 1, 2, 0)
		edicts = []Edict{{ID: RuneID{1, 1}, Amount: u(2)}}
		etch   = func(more ...uint64) []Uint128 {
			return append(ints(append([]uint64{tagFlags, flagEtching}, more...)...), edict...)
		}
		etched   = func(e Etching) Runestone { return Runestone{Edicts: edicts, Etching: &e} }
		four     = Rune(u(4))
		over64   = Uint128{Hi: 1}
		evenTag  = Cenotaph{Flaw: FlawUnrecognizedEvenTag}
		badID    = Cenotaph{Flaw: FlawEdictRuneID}
		trailing = Cenotaph{Flaw: FlawTrailingIntegers}
	)

	for name, tc := range map[string]struct {
		integers []Uint128
		stone    Runestone
		cenotaph Cenotaph
	}{
		"edict": {integers: edict, stone: Runestone{Edicts: edicts}},
		"edicts": {
			integers: ints(tagBody, 1, 1, 2, 0, 0, 3, 5, 0),
			stone:    Runestone{Edicts: []Edict{{ID: RuneID{1, 1}, Amount: u(2)}, {ID: RuneID{1, 4}, Amount: u(5)}}},
		},
		"edict to every output": {
			integers: ints(tagBody, 1, 1, 2, 1), stone: Runestone{Edicts: []Edict{{ID: RuneID{1, 1}, Amount: u(2), Output: 1}}},
		},
		"etching":                {integers: etch(), stone: etched(Etching{})},
		"etching with a name":    {integers: etch(tagRune, 4), stone: etched(Etching{Rune: &four})},
		"divisibility":           {integers: etch(tagRune, 4, tagDivisibility, 5), stone: etched(Etching{Rune: &four, Divisibility: ptr(uint8(5))})},
		"divisibility above max": {integers: etch(tagRune, 4, tagDivisibility, 39), stone: etched(Etching{Rune: &four})},
		"spacers above max":      {integers: etch(tagSpacers, MaxSpacers+1), stone: etched(Etching{})},
		"symbol":                 {integers: etch(tagSymbol, 'a'), stone: etched(Etching{Symbol: ptr('a')})},
		"symbol above max":       {integers: etch(tagSymbol, 0x110000), stone: etched(Etching{})},
		"symbol surrogate":       {integers: etch(tagSymbol, 0xd800), stone: etched(Etching{})},
		"values are not tags":    {integers: etch(tagDivisibility, tagBody), stone: etched(Etching{Divisibility: ptr(uint8(0))})},
		"duplicate odd tag":      {integers: etch(tagDivisibility, 4, tagDivisibility, 5), stone: etched(Etching{Divisibility: ptr(uint8(4))})},
		"unknown odd tag":        {integers: append(ints(127, 100), edict...), stone: Runestone{Edicts: edicts}},
		"term": {
			integers: append(ints(tagFlags, etchingWithTerms, tagOffsetEnd, 4), edict...),
			stone:    etched(Etching{Terms: &Terms{OffsetEnd: ptr(uint64(4))}}),
		},
		"everything": {
			integers: append(ints(
				tagFlags, etchingWithTerms|flagTurbo, tagRune, 4, tagDivisibility, 1, tagSpacers, 5, tagSymbol, 'a',
				tagOffsetEnd, 2, tagAmount, 3, tagPremine, 8, tagCap, 9, tagPointer, 0, tagMint, 1, tagMint, 1,
			), edict...),
			stone: Runestone{
				Edicts: edicts, Mint: &RuneID{1, 1}, Pointer: ptr(uint32(0)),
				Etching: &Etching{
					Divisibility: ptr(uint8(1)), Premine: ptr(u(8)), Rune: &four, Spacers: ptr(uint32(5)), Symbol: ptr('a'),
					Terms: &Terms{Amount: ptr(u(3)), Cap: ptr(u(9)), OffsetEnd: ptr(uint64(2))}, Turbo: true,
				},
			},
		},

		"unknown even tag":   {integers: append(ints(126, 0), edict...), cenotaph: evenTag},
		"unknown flag":       {integers: []Uint128{u(tagFlags), {Hi: 1 << 63}}, cenotaph: Cenotaph{Flaw: FlawUnrecognizedFlag}},
		"terms, no etching":  {integers: ints(tagFlags, flagTerms), cenotaph: Cenotaph{Flaw: FlawUnrecognizedFlag}},
		"duplicate even tag": {integers: etch(tagRune, 4, tagRune, 5), cenotaph: Cenotaph{Flaw: FlawUnrecognizedEvenTag, Etching: &four}},
		"term above max":     {integers: []Uint128{u(tagFlags), u(etchingWithTerms), u(tagOffsetEnd), over64}, cenotaph: evenTag},
		"tag without value":  {integers: ints(tagFlags, 1, tagFlags), cenotaph: Cenotaph{Flaw: FlawTruncatedField}},
		"half a mint":        {integers: ints(tagMint, 1), cenotaph: evenTag},
		"mint of 0:1":        {integers: ints(tagMint, 0, tagMint, 1), cenotaph: evenTag},
		"pointer too high":   {integers: ints(tagPointer, 1), cenotaph: evenTag},
		"huge pointer":       {integers: []Uint128{u(tagPointer), maxUint128}, cenotaph: evenTag},
		"flaw keeps the mint": {
			integers: ints(tagMint, 7, tagMint, 2, 126, 0), cenotaph: Cenotaph{Flaw: FlawUnrecognizedEvenTag, Mint: &RuneID{7, 2}},
		},
		"supply above 128 bits": {
			integers: []Uint128{u(tagFlags), u(etchingWithTerms), u(tagCap), over64, u(tagAmount), over64},
			cenotaph: Cenotaph{Flaw: FlawSupplyOverflow},
		},
		"premine takes the supply above 128 bits": {
			integers: []Uint128{u(tagFlags), u(etchingWithTerms), u(tagCap), u(1), u(tagAmount), u(1), u(tagPremine), maxUint128},
			cenotaph: Cenotaph{Flaw: FlawSupplyOverflow},
		},

		"edict of 0:1":              {integers: ints(tagBody, 0, 1, 2, 0), cenotaph: badID},
		"edict block above 64 bits": {integers: ints(tagBody, 1, 0, 0, 0, math.MaxUint64, 0, 0, 0), cenotaph: badID},
		"edict tx above 32 bits":    {integers: ints(tagBody, 1, 1, 0, 0, 0, math.MaxUint32, 0, 0), cenotaph: badID},
		"huge edict block":          {integers: append(slices.Clone(edict), maxUint128, u(1), u(0), u(0)), cenotaph: badID},
		"huge edict tx":             {integers: append(slices.Clone(edict), u(0), maxUint128, u(0), u(0)), cenotaph: badID},
		"edict output too high":     {integers: ints(tagBody, 1, 1, 2, 2), cenotaph: Cenotaph{Flaw: FlawEdictOutput}},
		"huge edict output":         {integers: ints(tagBody, 1, 1, 1, 1<<32), cenotaph: Cenotaph{Flaw: FlawEdictOutput}},
		"1 trailing integer":        {integers: append(slices.Clone(edict), ints(0)...), cenotaph: trailing},
		"2 trailing integers":       {integers: append(slices.Clone(edict), ints(0, 0)...), cenotaph: trailing},
		"3 trailing integers":       {integers: append(slices.Clone(edict), ints(0, 0, 0)...), cenotaph: trailing},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			stone, cenotaph := decipherPayload(payloadOf(tc.integers...), 1)

			if tc.cenotaph.Flaw != "" {
				require.Nil(t, stone)
				require.Equal(t, &tc.cenotaph, cenotaph)
			} else {
				require.Nil(t, cenotaph)
				require.Equal(t, &tc.stone, stone)
			}
		})
	}

	// each of these needs the etching flag, or the terms flag too
	for _, tag := range []uint64{
		tagPremine, tagRune, tagCap, tagAmount, tagOffsetStart, tagOffsetEnd, tagHeightStart, tagHeightEnd,
	} {
		_, cenotaph := decipherPayload(payloadOf(ints(tag, 0)...), 1)
		require.Equal(t, &evenTag, cenotaph, "tag %d", tag)

		if tag != tagPremine && tag != tagRune {
			_, cenotaph = decipherPayload(payloadOf(ints(tagFlags, flagEtching, tag, 0)...), 1)
			require.Equal(t, &evenTag, cenotaph, "tag %d without terms", tag)
		}
	}
}

func TestScriptSize(t *testing.T) {
	t.Parallel()

	const maxTx = math.MaxUint32

	var (
		first, last = Rune{}, Rune(maxUint128)
		u32, u64    = uint64(math.MaxUint32), u(math.MaxUint64)
		id          = RuneID{1_000_000, maxTx}
		repeat      = func(n int, id RuneID, amount Uint128) []Edict {
			return slices.Repeat([]Edict{{ID: id, Amount: amount}}, n)
		}
	)

	for _, tc := range []struct {
		size    int
		edicts  []Edict
		etching *Etching
	}{
		{size: 2},
		{size: 7, etching: &Etching{Rune: &first}},
		{size: 9, etching: &Etching{Rune: &first, Divisibility: ptr(uint8(MaxDivisibility))}},
		{size: 25, etching: &Etching{Rune: &last}},
		{size: 89, etching: &Etching{
			Divisibility: ptr(uint8(MaxDivisibility)), Premine: &u64, Rune: &last, Spacers: ptr(uint32(MaxSpacers)),
			Symbol: ptr('\U0010FFFF'), Turbo: true, Terms: &Terms{
				Cap: ptr(u(u32)), Amount: &u64, OffsetStart: &u32, OffsetEnd: &u32, HeightStart: &u32, HeightEnd: &u32,
			},
		}},
		{size: 32, edicts: repeat(1, RuneID{}, Uint128{}), etching: &Etching{Rune: &last, Divisibility: ptr(uint8(38))}},
		{size: 50, edicts: repeat(1, RuneID{}, maxUint128), etching: &Etching{Rune: &last, Divisibility: ptr(uint8(38))}},
		{size: 14, edicts: repeat(1, id, Uint128{})},
		{size: 32, edicts: repeat(1, id, maxUint128)},
		{size: 54, edicts: repeat(2, id, maxUint128)},
		{size: 76, edicts: repeat(3, id, maxUint128)},
		{size: 62, edicts: repeat(4, id, u64)},
		{size: 75, edicts: repeat(5, id, u64)},
		{size: 70, edicts: repeat(5, id, u(1_000_000_000_000_000_000))},
	} {
		stone := Runestone{Edicts: tc.edicts, Etching: tc.etching}

		script, err := stone.Script()
		require.NoError(t, err)
		require.Len(t, script, tc.size)

		size, err := stone.OutputSize()
		require.NoError(t, err)
		require.Equal(t, 8+1+tc.size, size, "value, script length, script")
	}
}

func TestScriptRoundTrip(t *testing.T) {
	t.Parallel()

	nine := Rune(u(9))
	full := Runestone{
		Edicts: []Edict{{ID: RuneID{5, 6}, Amount: u(4), Output: 1}, {ID: RuneID{2, 3}, Amount: u(1)}},
		Etching: &Etching{
			Divisibility: ptr(uint8(7)), Premine: ptr(u(8)), Rune: &nine, Spacers: ptr(uint32(10)), Symbol: ptr('@'), Turbo: true,
			Terms: &Terms{
				Cap: ptr(u(11)), HeightStart: ptr(uint64(12)), HeightEnd: ptr(uint64(13)), Amount: ptr(u(14)),
				OffsetStart: ptr(uint64(15)), OffsetEnd: ptr(uint64(16)),
			},
		},
		Mint:    &RuneID{17, 18},
		Pointer: ptr(uint32(0)),
	}

	payload, err := full.payload()
	require.NoError(t, err)
	require.Equal(t, payloadOf(ints(
		tagFlags, 7, tagRune, 9, tagDivisibility, 7, tagSpacers, 10, tagSymbol, '@', tagPremine, 8, tagAmount, 14, tagCap, 11,
		tagHeightStart, 12, tagHeightEnd, 13, tagOffsetStart, 15, tagOffsetEnd, 16, tagMint, 17, tagMint, 18, tagPointer, 0,
		tagBody, 2, 3, 1, 0, 3, 6, 4, 1,
	)...), payload)
	require.Equal(t, RuneID{5, 6}, full.Edicts[0].ID, "the runestone itself is not sorted")

	for _, stone := range []Runestone{
		{}, full, {Etching: &Etching{}}, {Etching: &Etching{Rune: &nine}},
		{Edicts: make([]Edict, 18)}, {Edicts: make([]Edict, 19)}, {Edicts: make([]Edict, 63)},
		{Edicts: make([]Edict, 64)}, {Edicts: make([]Edict, 16_383)},
	} {
		script, err := stone.Script()
		require.NoError(t, err)

		decoded, cenotaph := Decipher(txWith(script))
		require.Nil(t, cenotaph)

		slices.SortFunc(stone.Edicts, func(a, b Edict) int { return a.ID.Compare(b.ID) })
		require.Equal(t, &stone, decoded)
	}
}

func TestScriptInvalid(t *testing.T) {
	t.Parallel()

	for name, stone := range map[string]Runestone{
		"edict of 0:1":   {Edicts: []Edict{{ID: RuneID{0, 1}}}},
		"mint of 0:1":    {Mint: &RuneID{0, 1}},
		"divisibility":   {Etching: &Etching{Divisibility: ptr(uint8(MaxDivisibility + 1))}},
		"spacers":        {Etching: &Etching{Spacers: ptr(uint32(MaxSpacers + 1))}},
		"symbol":         {Etching: &Etching{Symbol: ptr(rune(0xd800))}},
		"supply":         {Etching: &Etching{Premine: &maxUint128, Terms: &Terms{Cap: ptr(u(1)), Amount: ptr(u(1))}}},
		"payload length": {Edicts: make([]Edict, 16_384)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := stone.OutputSize()
			require.ErrorIs(t, err, ErrInvalidRunestone)
		})
	}
}
