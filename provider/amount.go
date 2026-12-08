package provider

import (
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
)

// btcToSats converts a BTC amount as bitcoind prints it ("0.00012345", "50") to satoshis. For
// a fee rate in BTC/kvB the result is sat/kvB. It is exact (no floating point) and also takes
// exponent notation, which some proxies produce. A negative amount, one with more than eight
// decimals or one that does not fit an int64 is an error.
func btcToSats(amount json.Number) (int64, error) {
	if len(amount) == 0 || len(amount) > maxAmountChars {
		return 0, fmt.Errorf("invalid BTC amount %q", string(amount))
	}

	// big.Rat also reads fractions ("1/3") and hexadecimal; JSON numbers never use them.
	if strings.ContainsAny(string(amount), "/xXpP_") {
		return 0, fmt.Errorf("invalid BTC amount %q", string(amount))
	}

	r, ok := new(big.Rat).SetString(string(amount))
	if !ok || r.Sign() < 0 {
		return 0, fmt.Errorf("invalid BTC amount %q", string(amount))
	}

	r.Mul(r, big.NewRat(satsPerBTC, 1))

	if !r.IsInt() || !r.Num().IsInt64() {
		return 0, fmt.Errorf("invalid BTC amount %q", string(amount))
	}

	return r.Num().Int64(), nil
}
