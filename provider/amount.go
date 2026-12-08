package provider

import (
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"strings"
)

// btcToSats converts a BTC amount as bitcoind prints it ("0.00012345", "50") to satoshis. For
// a fee rate in BTC/kvB the result is sat/kvB. It is exact (no floating point) and also takes
// exponent notation, which some proxies produce. A negative amount, one with more than eight
// decimals or one above the supply of 21,000,000 BTC is an error.
func btcToSats(amount json.Number) (int64, error) {
	if len(amount) == 0 || len(amount) > maxAmountChars {
		return 0, fmt.Errorf("%w: BTC amount %q", ErrInvalidResponse, string(amount))
	}

	// big.Rat also reads fractions ("1/3") and hexadecimal; JSON numbers never use them.
	if strings.ContainsAny(string(amount), "/xXpP_") {
		return 0, fmt.Errorf("%w: BTC amount %q", ErrInvalidResponse, string(amount))
	}

	r, ok := new(big.Rat).SetString(string(amount))
	if !ok || r.Sign() < 0 {
		return 0, fmt.Errorf("%w: BTC amount %q", ErrInvalidResponse, string(amount))
	}

	r.Mul(r, big.NewRat(satsPerBTC, 1))

	if !r.IsInt() || !r.Num().IsInt64() || r.Num().Int64() > maxSatoshi {
		return 0, fmt.Errorf("%w: BTC amount %q", ErrInvalidResponse, string(amount))
	}

	return r.Num().Int64(), nil
}

// btcPerKvBToFeeRate converts a fee rate in BTC/kvB to a FeeRate in sat/vB and refuses one
// above maxRate.
func btcPerKvBToFeeRate(amount json.Number, maxRate FeeRate) (FeeRate, error) {
	satPerKvB, err := btcToSats(amount) // already an ErrInvalidResponse
	if err != nil {
		return 0, fmt.Errorf("fee rate: %w", err)
	}

	rate, err := checkFeeRate(feeRateFromSatPerKvB(satPerKvB), maxRate)
	if err != nil {
		return 0, fmt.Errorf("fee rate: %w", err)
	}

	return rate, nil
}

// checkFeeRate returns rate when it is finite, not negative and not above maxRate (0 means
// DefaultMaxFeeRate).
func checkFeeRate(rate, maxRate FeeRate) (FeeRate, error) {
	if maxRate <= 0 {
		maxRate = DefaultMaxFeeRate
	}

	if math.IsNaN(float64(rate)) || math.IsInf(float64(rate), 0) || rate < 0 || rate > maxRate {
		return 0, fmt.Errorf("%w: %v sat/vB is outside 0 to %v", ErrInvalidResponse, float64(rate), float64(maxRate))
	}

	return rate, nil
}
