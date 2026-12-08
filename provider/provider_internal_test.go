package provider

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"

	"github.com/stretchr/testify/require"
)

func TestBtcToSats(t *testing.T) {
	t.Parallel()

	for in, want := range map[string]int64{
		"0":                 0,
		"0.00000001":        1,
		"0.00012345":        12_345,
		"1":                 100_000_000,
		"1.5":               150_000_000,
		"50.0":              5_000_000_000,
		"21000000":          2_100_000_000_000_000,
		"1e-05":             1_000,
		"1E-8":              1,
		"0.1":               10_000_000,
		"0.29":              29_000_000, // 0.29*1e8 is 28999999.999999996 in floating point
		"21000000.00000000": 2_100_000_000_000_000,
	} {
		got, err := btcToSats(json.Number(in))
		require.NoError(t, err, in)
		require.Equal(t, want, got, in)
	}

	for _, in := range []string{
		"", "-1", "abc", "0.000000001", "1.5.2", "NaN", "9223372036854775807", "0x10", "1e400",
		"00000000000000000000000000000000000000001",
		"21000000.00000001", "21000001", "-0.00000001", "1e9",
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

func TestSatPerKvBIsSafe(t *testing.T) {
	t.Parallel()

	require.EqualValues(t, 0, FeeRate(math.NaN()).SatPerKvB())
	require.EqualValues(t, 0, FeeRate(-5).SatPerKvB())
	require.EqualValues(t, 0, FeeRate(math.Inf(-1)).SatPerKvB())
	require.EqualValues(t, math.MaxInt64, FeeRate(math.Inf(1)).SatPerKvB())
	require.EqualValues(t, math.MaxInt64, FeeRate(1e300).SatPerKvB())
}

func TestCheckFeeRate(t *testing.T) {
	t.Parallel()

	for rate, ok := range map[FeeRate]bool{
		0: true, 1: true, 10_000: true, 10_000.01: false, -1: false,
		FeeRate(math.NaN()): false, FeeRate(math.Inf(1)): false,
	} {
		_, err := checkFeeRate(rate, 0)
		require.Equal(t, ok, err == nil, "%v", float64(rate))

		if err != nil {
			require.ErrorIs(t, err, ErrInvalidResponse)
		}
	}

	_, err := checkFeeRate(60, 50)
	require.ErrorIs(t, err, ErrInvalidResponse)
}

func TestMerkleRoot(t *testing.T) {
	t.Parallel()

	a, b, c := chainhash.Hash{1}, chainhash.Hash{2}, chainhash.Hash{3}

	one, err := merkleRoot([]chainhash.Hash{a})
	require.NoError(t, err)
	require.Equal(t, a, one)

	pair := func(x, y chainhash.Hash) chainhash.Hash { return chainhash.DoubleHashH(append(x[:], y[:]...)) }

	three, err := merkleRoot([]chainhash.Hash{a, b, c})
	require.NoError(t, err)
	require.Equal(t, pair(pair(a, b), pair(c, c)), three)

	// Mainnet: the genesis block has one transaction, so its root is its txid; block 170 holds the
	// first bitcoin payment, two transactions. The roots are the published ones.
	genesis, err := chainhash.NewHashFromStr("4a5e1e4baab89f3a32518a88c31bc87f618f76673e2cc77ab2127b7afdeda33b")
	require.NoError(t, err)

	got, err := merkleRoot([]chainhash.Hash{*genesis})
	require.NoError(t, err)
	require.Equal(t, *genesis, got)

	txA, err := chainhash.NewHashFromStr("b1fea52486ce0c62bb442b530a3f0132b826c74e473d1f2c220bfa78111c5082")
	require.NoError(t, err)

	txB, err := chainhash.NewHashFromStr("f4184fc596403b9d638783cf57adfe4c75c605f6356fbc91338530e9831e9e16")
	require.NoError(t, err)

	got, err = merkleRoot([]chainhash.Hash{*txA, *txB})
	require.NoError(t, err)
	require.Equal(t, "7dac2c5666815c17a3b36427de37bb9d2e2c5ccec3f8633eb91a4205cb4c10ff", got.String())

	// [a b c c] has the root of [a b c]; it is refused (CVE-2012-2459).
	_, err = merkleRoot([]chainhash.Hash{a, b, c, c})
	require.ErrorIs(t, err, ErrInvalidResponse)

	_, err = merkleRoot(nil)
	require.ErrorIs(t, err, ErrInvalidResponse)
}
