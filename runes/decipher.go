package runes

import (
	"unicode/utf8"

	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// Flaw is what makes a runestone a cenotaph.
type Flaw string

// The flaws, checked in the order in which the message is read. A cenotaph has the first one.
const (
	FlawOpcode              Flaw = "non-pushdata opcode in OP_RETURN"
	FlawInvalidScript       Flaw = "invalid script in OP_RETURN"
	FlawVarint              Flaw = "invalid varint"
	FlawTruncatedField      Flaw = "field with missing value"
	FlawTrailingIntegers    Flaw = "trailing integers in body"
	FlawEdictRuneID         Flaw = "invalid rune ID in edict"
	FlawEdictOutput         Flaw = "edict output greater than transaction output count"
	FlawSupplyOverflow      Flaw = "supply overflows u128"
	FlawUnrecognizedFlag    Flaw = "unrecognized flag"
	FlawUnrecognizedEvenTag Flaw = "unrecognized even tag"
)

// Cenotaph is a malformed runestone. It burns every rune in the inputs of its transaction.
type Cenotaph struct {
	Flaw Flaw
	// Etching is the name that is etched, with no supply, when the message has one.
	Etching *Rune
	// Mint is the rune that is minted, and burned, when the message has one.
	Mint *RuneID
}

// Decipher returns the runestone or the cenotaph of a transaction. Both are nil when the transaction
// has neither.
func Decipher(tx *wire.MsgTx) (*Runestone, *Cenotaph) {
	for _, out := range tx.TxOut {
		tokenizer := txscript.MakeScriptTokenizer(0, out.PkScript)
		if !tokenizer.Next() || tokenizer.Opcode() != txscript.OP_RETURN ||
			!tokenizer.Next() || tokenizer.Opcode() != protocolOpcode {
			continue
		}

		var payload []byte

		for tokenizer.Next() {
			if tokenizer.Opcode() > txscript.OP_PUSHDATA4 {
				return nil, &Cenotaph{Flaw: FlawOpcode}
			}

			payload = append(payload, tokenizer.Data()...)
		}

		if tokenizer.Err() != nil {
			return nil, &Cenotaph{Flaw: FlawInvalidScript}
		}

		return decipherPayload(payload, len(tx.TxOut))
	}

	return nil, nil
}

func decipherPayload(payload []byte, outputs int) (*Runestone, *Cenotaph) {
	var integers []Uint128

	for len(payload) > 0 {
		integer, n, err := readVarint(payload)
		if err != nil {
			return nil, &Cenotaph{Flaw: FlawVarint}
		}

		integers, payload = append(integers, integer), payload[n:]
	}

	msg := parseMessage(integers, outputs)
	stone := &Runestone{Edicts: msg.edicts}
	flags := orZero(msg.fields.uint128(tagFlags))

	takeFlag := func(mask uint64) bool {
		set := flags.Lo&mask != 0
		flags.Lo &^= mask

		return set
	}

	if takeFlag(flagEtching) {
		stone.Etching = msg.fields.etching(takeFlag(flagTerms))
		stone.Etching.Turbo = takeFlag(flagTurbo)

		if _, fits := stone.Etching.supply(); !fits {
			msg.addFlaw(FlawSupplyOverflow)
		}
	}

	stone.Mint = msg.fields.mint()
	stone.Pointer = take(msg.fields, tagPointer, func(u Uint128) (uint32, bool) {
		pointer, fits := toUint32(u)

		return pointer, fits && uint64(pointer) < uint64(outputs) //nolint:gosec // a length
	})

	if !flags.IsZero() {
		msg.addFlaw(FlawUnrecognizedFlag)
	}

	// what was not taken is unknown, invalid or there twice
	for tag := range msg.fields {
		if tag.Lo%2 == 0 {
			msg.addFlaw(FlawUnrecognizedEvenTag)
		}
	}

	if msg.flaw == "" {
		return stone, nil
	}

	cenotaph := &Cenotaph{Flaw: msg.flaw, Mint: stone.Mint}
	if stone.Etching != nil {
		cenotaph.Etching = stone.Etching.Rune
	}

	return nil, cenotaph
}

// message is a payload split into fields and edicts, before the fields get their meaning.
type message struct {
	fields fields
	edicts []Edict
	flaw   Flaw
}

func (m *message) addFlaw(flaw Flaw) {
	if m.flaw == "" {
		m.flaw = flaw
	}
}

func parseMessage(integers []Uint128, outputs int) *message {
	msg := &message{fields: fields{}}

	for len(integers) > 0 {
		tag := integers[0]
		if tag == NewUint128(tagBody) {
			msg.parseEdicts(integers[1:], outputs)

			break
		}

		if len(integers) == 1 {
			msg.addFlaw(FlawTruncatedField)

			break
		}

		msg.fields[tag] = append(msg.fields[tag], integers[1])
		integers = integers[2:]
	}

	return msg
}

func (m *message) parseEdicts(integers []Uint128, outputs int) {
	var id RuneID

	for ; len(integers) > 0; integers = integers[4:] {
		if len(integers) < 4 {
			m.addFlaw(FlawTrailingIntegers)

			return
		}

		next, valid := id.next(integers[0], integers[1])
		if !valid {
			m.addFlaw(FlawEdictRuneID)

			return
		}

		// the number of outputs itself is valid, see Edict
		output, fits := toUint32(integers[3])
		if !fits || uint64(output) > uint64(outputs) { //nolint:gosec // a length
			m.addFlaw(FlawEdictOutput)

			return
		}

		id = next
		m.edicts = append(m.edicts, Edict{ID: id, Amount: integers[2], Output: output})
	}
}

// fields are the values of each tag in their order.
type fields map[Uint128][]Uint128

// take removes the first value of the tag and returns it converted. It returns nil and removes nothing
// when there is no value or it is not valid.
func take[T any](f fields, tag uint64, convert func(Uint128) (T, bool)) *T {
	values := f[NewUint128(tag)]
	if len(values) == 0 {
		return nil
	}

	value, valid := convert(values[0])
	if !valid {
		return nil
	}

	f.drop(tag, 1)

	return &value
}

func (f fields) drop(tag uint64, n int) {
	key := NewUint128(tag)

	if f[key] = f[key][n:]; len(f[key]) == 0 {
		delete(f, key)
	}
}

func (f fields) uint128(tag uint64) *Uint128 {
	return take(f, tag, func(u Uint128) (Uint128, bool) { return u, true })
}

func (f fields) uint64(tag uint64) *uint64 {
	return take(f, tag, Uint128.Uint64)
}

func (f fields) mint() *RuneID {
	values := f[NewUint128(tagMint)]
	if len(values) < 2 {
		return nil
	}

	id, valid := runeIDFrom(values[0], values[1])
	if !valid {
		return nil
	}

	f.drop(tagMint, 2)

	return &id
}

func (f fields) etching(hasTerms bool) *Etching {
	etching := &Etching{
		Divisibility: take(f, tagDivisibility, func(u Uint128) (uint8, bool) {
			return uint8(u.Lo), u.Cmp(NewUint128(MaxDivisibility)) <= 0 //nolint:gosec // used only when it fits
		}),
		Premine: f.uint128(tagPremine),
		Rune:    (*Rune)(f.uint128(tagRune)),
		Spacers: take(f, tagSpacers, func(u Uint128) (uint32, bool) {
			spacers, fits := toUint32(u)

			return spacers, fits && spacers <= MaxSpacers
		}),
		Symbol: take(f, tagSymbol, func(u Uint128) (rune, bool) {
			if u.Cmp(NewUint128(utf8.MaxRune)) > 0 {
				return 0, false
			}

			symbol := rune(u.Lo) //nolint:gosec // at most utf8.MaxRune

			return symbol, utf8.ValidRune(symbol)
		}),
	}

	if hasTerms {
		etching.Terms = &Terms{
			Amount:      f.uint128(tagAmount),
			Cap:         f.uint128(tagCap),
			HeightStart: f.uint64(tagHeightStart),
			HeightEnd:   f.uint64(tagHeightEnd),
			OffsetStart: f.uint64(tagOffsetStart),
			OffsetEnd:   f.uint64(tagOffsetEnd),
		}
	}

	return etching
}
