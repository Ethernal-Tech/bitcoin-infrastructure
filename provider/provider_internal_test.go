package provider

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBtcToSats(t *testing.T) {
	t.Parallel()

	for in, want := range map[string]int64{
		"0":          0,
		"0.00000001": 1,
		"0.00012345": 12_345,
		"1":          100_000_000,
		"1.5":        150_000_000,
		"50.0":       5_000_000_000,
		"21000000":   2_100_000_000_000_000,
		"1e-05":      1_000,
		"1E-8":       1,
		"0.1":        10_000_000,
		"0.29":       29_000_000, // 0.29*1e8 is 28999999.999999996 in floating point
	} {
		got, err := btcToSats(json.Number(in))
		require.NoError(t, err, in)
		require.Equal(t, want, got, in)
	}

	for _, in := range []string{
		"", "-1", "abc", "0.000000001", "1.5.2", "NaN", "9223372036854775807", "0x10", "1e400",
		"00000000000000000000000000000000000000001",
	} {
		_, err := btcToSats(json.Number(in))
		require.Error(t, err, in)
	}
}

func TestFeeRateUnits(t *testing.T) {
	t.Parallel()

	require.InDelta(t, 1.0, float64(feeRateFromSatPerKvB(1000)), 1e-12)
	require.InDelta(t, 0.1, float64(feeRateFromSatPerKvB(100)), 1e-12)
	require.EqualValues(t, 1000, FeeRate(1).SatPerKvB())
	require.EqualValues(t, 1027, FeeRate(1.027).SatPerKvB())
	require.EqualValues(t, 12_345, feeRateFromSatPerKvB(12_345).SatPerKvB())
}

func TestMapRejection(t *testing.T) {
	t.Parallel()

	for msg, want := range map[string]error{
		"Transaction already in block chain":      ErrAlreadyInChain,
		"Transaction outputs already in utxo set": ErrAlreadyInChain,
		"txn-already-known":                       ErrAlreadyKnown,
		"TXN-ALREADY-IN-MEMPOOL":                  ErrAlreadyKnown,
		"bad-txns-inputs-missingorspent":          ErrMissingInputs,
		"missing-inputs":                          ErrMissingInputs,
		"Missing inputs":                          ErrMissingInputs,
		"min relay fee not met":                   nil,
		"":                                        nil,
		"sendrawtransaction RPC error -25: bad-txns-inputs-missingorspent": ErrMissingInputs,
	} {
		require.Equal(t, want, mapRejection(msg), msg)
	}
}

func TestTxStateString(t *testing.T) {
	t.Parallel()

	require.Equal(t, "not found", TxStateNotFound.String())
	require.Equal(t, "mempool", TxStateMempool.String())
	require.Equal(t, "confirmed", TxStateConfirmed.String())
	require.Equal(t, "unknown", TxState(42).String())
}
