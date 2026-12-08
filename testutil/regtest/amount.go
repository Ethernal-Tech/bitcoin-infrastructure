package regtest

import (
	"fmt"
	"strconv"
	"strings"
)

const satsPerBTC = 100_000_000

// FormatBTC formats sats as a BTC amount with eight decimals, the form bitcoind RPC takes
// ("0.00012345"). It avoids floating point, which cannot represent most amounts exactly.
func FormatBTC(sats int64) string {
	sign := ""
	if sats < 0 {
		sign = "-"
		sats = -sats
	}

	return fmt.Sprintf("%s%d.%08d", sign, sats/satsPerBTC, sats%satsPerBTC)
}

// ParseBTC converts a BTC amount as bitcoind prints it ("1.5", "0.00012345", "50") to sats.
// More than eight decimals is an error.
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

	var fracSats int64

	if frac != "" {
		fracSats, err = strconv.ParseInt(frac+strings.Repeat("0", 8-len(frac)), 10, 64)
		if err != nil || fracSats < 0 {
			return 0, fmt.Errorf("invalid BTC amount %q", amount)
		}
	}

	sats := btc*satsPerBTC + fracSats
	if negative {
		sats = -sats
	}

	return sats, nil
}
