package txbuilder

import (
	"bytes"
	"encoding/binary"

	"github.com/btcsuite/btcd/txscript/v2"
)

const (
	// AnchorValue is the value in satoshis of the pay-to-anchor output of a payout and of its
	// cancel. It is the dust limit of the anchor, so the output relays, and a relayer spends it
	// back through its boost child.
	AnchorValue = 240

	// anchorVSize and tagVSize are the sizes of the anchor output (8 + 1 + 4) and of the tag
	// output (8 + 1 + 14).
	anchorVSize = 13
	tagVSize    = 23

	batchTagMagic  = "SKYB"
	cancelTagMagic = "SKYC"
	tagMagicSize   = 4
	// tagPayloadSize is the magic and the batch id (u64, little endian).
	tagPayloadSize = tagMagicSize + 8
)

// anchorScript is the pay-to-anchor output script, OP_1 <0x4e73>.
var anchorScript = []byte{txscript.OP_1, 0x02, 0x4e, 0x73}

// AnchorScript returns the pay-to-anchor scriptPubKey every payout and cancel carries so that
// anyone can attach a fee-bumping child to it.
func AnchorScript() []byte {
	return append([]byte(nil), anchorScript...)
}

// IsAnchorScript reports whether the script is the pay-to-anchor script.
func IsAnchorScript(pkScript []byte) bool {
	return bytes.Equal(pkScript, anchorScript)
}

// BatchTagScript returns the data carrier script of a batch: OP_RETURN, then a 12-byte push of
// "SKYB" and the batch id as a little-endian uint64.
func BatchTagScript(batchID uint64) []byte {
	return tagScript(batchTagMagic, batchID)
}

// CancelTagScript returns the data carrier script of a cancel: as BatchTagScript with "SKYC".
func CancelTagScript(batchID uint64) []byte {
	return tagScript(cancelTagMagic, batchID)
}

// ParseBatchTag returns the batch id of a script that is exactly BatchTagScript of that id.
func ParseBatchTag(pkScript []byte) (batchID uint64, ok bool) {
	return parseTag(pkScript, batchTagMagic)
}

// ParseCancelTag returns the batch id of a script that is exactly CancelTagScript of that id.
func ParseCancelTag(pkScript []byte) (batchID uint64, ok bool) {
	return parseTag(pkScript, cancelTagMagic)
}

func tagScript(magic string, batchID uint64) []byte {
	payload := make([]byte, tagPayloadSize)
	copy(payload, magic)
	binary.LittleEndian.PutUint64(payload[tagMagicSize:], batchID)

	script := make([]byte, 0, 2+tagPayloadSize)
	script = append(script, txscript.OP_RETURN, tagPayloadSize)

	return append(script, payload...)
}

func parseTag(pkScript []byte, magic string) (uint64, bool) {
	if len(pkScript) != 2+tagPayloadSize || pkScript[0] != txscript.OP_RETURN || pkScript[1] != tagPayloadSize ||
		string(pkScript[2:2+tagMagicSize]) != magic {
		return 0, false
	}

	return binary.LittleEndian.Uint64(pkScript[2+tagMagicSize:]), true
}
