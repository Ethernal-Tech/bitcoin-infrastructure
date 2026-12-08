package regtest

import (
	"fmt"
	"strconv"
	"strings"
)

const (
	satsPerBTC = 100_000_000
	// maxBTC is Bitcoin's supply cap. ParseBTC rejects larger amounts, which also keeps the
	// conversion to sats far from int64 overflow.
	maxBTC = 21_000_000
)

// FormatBTC formats sats as a BTC amount with eight decimals, the form bitcoind RPC takes
// ("0.00012345"). It avoids floating point, which cannot represent most amounts exactly.
func FormatBTC(sats int64) string {
	sign := ""
	magnitude := uint64(sats) //nolint:gosec // two's complement reinterpretation, fixed below

	if sats < 0 {
		sign = "-"
		// -sats overflows for math.MinInt64; negating in uint64 does not.
		magnitude = -magnitude
	}

	return fmt.Sprintf("%s%d.%08d", sign, magnitude/satsPerBTC, magnitude%satsPerBTC)
}

// ParseBTC converts a BTC amount as bitcoind prints it ("1.5", "0.00012345", "50") to sats.
// More than eight decimals or more than 21,000,000 BTC is an error.
func ParseBTC(amount string) (int64, error) {
	amount = strings.TrimSpace(amount)

	negative := strings.HasPrefix(amount, "-")
	whole, frac, _ := strings.Cut(strings.TrimPrefix(amount, "-"), ".")

	if whole == "" || len(frac) > 8 || strings.ContainsAny(whole[:1], "+-") || strings.HasPrefix(frac, "+") {
		return 0, fmt.Errorf("invalid BTC amount %q", amount)
	}

	btc, err := strconv.ParseInt(whole, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid BTC amount %q: %w", amount, err)
	}

	if btc > maxBTC {
		return 0, fmt.Errorf("invalid BTC amount %q: above the 21,000,000 BTC supply", amount)
	}

	var fracSats int64

	if frac != "" {
		fracSats, err = strconv.ParseInt(frac+strings.Repeat("0", 8-len(frac)), 10, 64)
		if err != nil || fracSats < 0 {
			return 0, fmt.Errorf("invalid BTC amount %q", amount)
		}
	}

	sats := btc*satsPerBTC + fracSats
	if sats > maxBTC*satsPerBTC {
		return 0, fmt.Errorf("invalid BTC amount %q: above the 21,000,000 BTC supply", amount)
	}

	if negative {
		sats = -sats
	}

	return sats, nil
}
