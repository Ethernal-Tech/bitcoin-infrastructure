package sendtx

import (
	"bytes"
	"errors"
	"fmt"
	"io"

	"github.com/btcsuite/btcd/wire/v2"
)

// The SKY note v1 is the payload of the OP_RETURN output of a deposit. Layout, in order:
//
//	offset  size   field
//	0       3      magic "SKY" (0x534B59)
//	3       1      version, 1
//	4       1      type: 1 bridge, 2 fund
//	5       1      destination chain id (the numbering of the bridge contracts)
//	6       1      receiver encoding: 0 raw 20 B (EVM), 1 raw 32 B (Solana), 2 Cardano raw address
//	7       0|1    receiver length, only for encoding 2 (1..57)
//	..      n      receiver bytes
//	..      1-5    bridging fee in satoshis, CompactSize
//	..      1-5    operation fee in satoshis, CompactSize
//
// Both fees are at most MaxFee (2^32-1), so a CompactSize takes at most 5 bytes and the longest
// note (Cardano base address, 57 bytes) is 75 bytes: it always fits one direct push.
const (
	// Version1 is the only note version.
	Version1 = 1
	// MaxNoteSize is the largest note the codec accepts, the standard OP_RETURN payload limit
	// of nodes before Bitcoin Core 30.
	MaxNoteSize = 80
	// MaxFee is the largest bridging or operation fee a note can carry, in satoshis.
	MaxFee = 0xffff_ffff
	// MaxCardanoReceiverLen is the length of a Cardano base address (header, payment and stake
	// key hashes), the longest receiver.
	MaxCardanoReceiverLen = 57

	evmReceiverLen    = 20
	solanaReceiverLen = 32
	headerLen         = 7 // magic, version, type, chain id and encoding
)

// Magic is the first three bytes of a note, "SKY".
var Magic = [3]byte{0x53, 0x4B, 0x59}

// ErrInvalidNote is the root of every error of Encode and Decode: the note is not a valid
// SKY v1 note.
var ErrInvalidNote = errors.New("invalid SKY note")

// NoteType tells what a note asks for.
type NoteType uint8

const (
	// TypeBridge is a deposit that is bridged to a receiver on the destination chain.
	TypeBridge NoteType = 1
	// TypeFund is a deposit that increases the hot wallet of the destination chain.
	TypeFund NoteType = 2
)

func (t NoteType) String() string {
	switch t {
	case TypeBridge:
		return "bridge"
	case TypeFund:
		return "fund"
	default:
		return fmt.Sprintf("unknown(%d)", uint8(t))
	}
}

// ReceiverEncoding tells how the receiver bytes of a note are laid out.
type ReceiverEncoding uint8

const (
	// EncodingEVM is a raw 20-byte EVM address.
	EncodingEVM ReceiverEncoding = 0
	// EncodingSolana is a raw 32-byte Solana public key.
	EncodingSolana ReceiverEncoding = 1
	// EncodingCardano is the raw bytes of a Cardano address, prefixed by one length byte.
	EncodingCardano ReceiverEncoding = 2
)

// Receiver is the destination address of a deposit.
type Receiver struct {
	Encoding ReceiverEncoding
	// Bytes are the raw address: 20 bytes for EVM, 32 for Solana, 1..57 for Cardano.
	Bytes []byte
}

// Validate checks that the receiver has a known encoding and a length that fits it.
func (r Receiver) Validate() error {
	switch r.Encoding {
	case EncodingEVM:
		if len(r.Bytes) != evmReceiverLen {
			return fmt.Errorf("%w: EVM receiver must be %d bytes, got %d", ErrInvalidNote, evmReceiverLen, len(r.Bytes))
		}
	case EncodingSolana:
		if len(r.Bytes) != solanaReceiverLen {
			return fmt.Errorf("%w: Solana receiver must be %d bytes, got %d", ErrInvalidNote, solanaReceiverLen, len(r.Bytes))
		}
	case EncodingCardano:
		if len(r.Bytes) == 0 || len(r.Bytes) > MaxCardanoReceiverLen {
			return fmt.Errorf("%w: Cardano receiver must be 1..%d bytes, got %d",
				ErrInvalidNote, MaxCardanoReceiverLen, len(r.Bytes))
		}
	default:
		return fmt.Errorf("%w: unknown receiver encoding %d", ErrInvalidNote, uint8(r.Encoding))
	}

	return nil
}

// Note is the decoded content of a SKY v1 note.
type Note struct {
	Type NoteType
	// DestChainID is the destination chain, numbered as in the bridge contracts. The codec does
	// not know which ids exist; the caller checks it against its configuration.
	DestChainID uint8
	Receiver    Receiver
	// BridgingFee and OperationFee are in satoshis, each at most MaxFee.
	BridgingFee  uint64
	OperationFee uint64
}

// fees returns the sum of both fees. The note must be valid: each fee is then at most MaxFee,
// so the sum cannot overflow.
func (n *Note) fees() uint64 {
	return n.BridgingFee + n.OperationFee
}

// Validate checks every field of the note.
func (n *Note) Validate() error {
	if n.Type != TypeBridge && n.Type != TypeFund {
		return fmt.Errorf("%w: unknown type %d", ErrInvalidNote, uint8(n.Type))
	}

	if err := n.Receiver.Validate(); err != nil {
		return err
	}

	if n.BridgingFee > MaxFee {
		return fmt.Errorf("%w: bridging fee %d above %d", ErrInvalidNote, n.BridgingFee, uint64(MaxFee))
	}

	if n.OperationFee > MaxFee {
		return fmt.Errorf("%w: operation fee %d above %d", ErrInvalidNote, n.OperationFee, uint64(MaxFee))
	}

	return nil
}

// Encode returns the note payload (without the OP_RETURN script around it).
func (n *Note) Encode() ([]byte, error) {
	if err := n.Validate(); err != nil {
		return nil, err
	}

	buf := bytes.NewBuffer(make([]byte, 0, MaxNoteSize))
	buf.Write(Magic[:])
	buf.Write([]byte{Version1, byte(n.Type), n.DestChainID, byte(n.Receiver.Encoding)})

	if n.Receiver.Encoding == EncodingCardano {
		buf.WriteByte(byte(len(n.Receiver.Bytes))) //nolint:gosec // 1..57, checked by Validate
	}

	buf.Write(n.Receiver.Bytes)

	// writes to a bytes.Buffer do not fail
	_ = wire.WriteVarInt(buf, 0, n.BridgingFee)
	_ = wire.WriteVarInt(buf, 0, n.OperationFee)

	if buf.Len() > MaxNoteSize { // cannot happen with the fee cap; kept as a guard
		return nil, fmt.Errorf("%w: %d bytes, more than %d", ErrInvalidNote, buf.Len(), MaxNoteSize)
	}

	return buf.Bytes(), nil
}

// DecodeNote parses a note payload. It is strict: it rejects a wrong magic, an unknown
// version, type or receiver encoding, a receiver of the wrong length, a CompactSize that is not
// the shortest form, fees above MaxFee, truncated data and any trailing byte.
func DecodeNote(payload []byte) (*Note, error) {
	if len(payload) > MaxNoteSize {
		return nil, fmt.Errorf("%w: %d bytes, more than %d", ErrInvalidNote, len(payload), MaxNoteSize)
	}

	if len(payload) < headerLen || !bytes.Equal(payload[:3], Magic[:]) {
		return nil, fmt.Errorf("%w: missing magic", ErrInvalidNote)
	}

	if payload[3] != Version1 {
		return nil, fmt.Errorf("%w: unsupported version %d", ErrInvalidNote, payload[3])
	}

	n := &Note{
		Type:        NoteType(payload[4]),
		DestChainID: payload[5],
		Receiver:    Receiver{Encoding: ReceiverEncoding(payload[6])},
	}

	if n.Type != TypeBridge && n.Type != TypeFund {
		return nil, fmt.Errorf("%w: unknown type %d", ErrInvalidNote, payload[4])
	}

	r := bytes.NewReader(payload[headerLen:])

	var receiverLen int

	switch n.Receiver.Encoding {
	case EncodingEVM:
		receiverLen = evmReceiverLen
	case EncodingSolana:
		receiverLen = solanaReceiverLen
	case EncodingCardano:
		l, err := r.ReadByte()
		if err != nil {
			return nil, fmt.Errorf("%w: missing receiver length", ErrInvalidNote)
		}

		receiverLen = int(l)
	default:
		return nil, fmt.Errorf("%w: unknown receiver encoding %d", ErrInvalidNote, payload[6])
	}

	if receiverLen > r.Len() {
		return nil, fmt.Errorf("%w: truncated receiver", ErrInvalidNote)
	}

	n.Receiver.Bytes = make([]byte, receiverLen)
	_, _ = io.ReadFull(r, n.Receiver.Bytes) // length checked above

	var err error

	if n.BridgingFee, err = wire.ReadVarInt(r, 0); err != nil {
		return nil, fmt.Errorf("%w: bridging fee: %w", ErrInvalidNote, err)
	}

	if n.OperationFee, err = wire.ReadVarInt(r, 0); err != nil {
		return nil, fmt.Errorf("%w: operation fee: %w", ErrInvalidNote, err)
	}

	if r.Len() != 0 {
		return nil, fmt.Errorf("%w: %d trailing bytes", ErrInvalidNote, r.Len())
	}

	if err := n.Validate(); err != nil {
		return nil, err
	}

	return n, nil
}
