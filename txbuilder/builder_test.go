package txbuilder_test

import (
	"fmt"
	"math"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
)

func p2wpkh(b byte) []byte {
	s := make([]byte, 22)
	s[0], s[1] = txscript.OP_0, 20

	for i := 2; i < len(s); i++ {
		s[i] = b
	}

	return s
}

func p2tr(b byte) []byte {
	s := make([]byte, 34)
	s[0], s[1] = txscript.OP_1, 32

	for i := 2; i < len(s); i++ {
		s[i] = b
	}

	return s
}

func p2pkh(b byte) []byte {
	s := []byte{txscript.OP_DUP, txscript.OP_HASH160, 20}
	for range 20 {
		s = append(s, b)
	}

	return append(s, txscript.OP_EQUALVERIFY, txscript.OP_CHECKSIG)
}

func utxo(n int, value int64, script []byte) txbuilder.Input {
	return txbuilder.Input{
		Utxo: provider.Utxo{
			OutPoint:  wire.OutPoint{Hash: chainhash.HashH([]byte(fmt.Sprint(n))), Index: 0},
			Value:     value,
			Confirmed: true,
		},
		PkScript: script,
	}
}

func TestVSizeKnownValues(t *testing.T) {
	t.Parallel()

	user, dest := p2wpkh(1), p2wpkh(2)

	// 1 P2WPKH input, 2 P2WPKH outputs: 10.5 + 68 + 2*31 = 140.5, rounded up.
	res, err := txbuilder.Build(txbuilder.Params{
		Candidates: []txbuilder.Input{utxo(1, 100_000, user)},
		Outputs:    []txbuilder.Output{{PkScript: dest, Value: 50_000}}, ChangeScript: user, FeeRate: 1,
	})
	require.NoError(t, err)
	require.Equal(t, 141, res.VSize)
	require.EqualValues(t, 141, res.Fee)
	require.Equal(t, 1, res.ChangeIndex)

	// 1 P2TR input, 2 P2TR outputs: 10.5 + 57.5 + 2*43 = 154.
	tr := p2tr(1)
	res, err = txbuilder.Build(txbuilder.Params{
		Candidates: []txbuilder.Input{utxo(1, 100_000, tr)},
		Outputs:    []txbuilder.Output{{PkScript: p2tr(2), Value: 50_000}}, ChangeScript: tr, FeeRate: 1,
	})
	require.NoError(t, err)
	require.Equal(t, 154, res.VSize)

	// 1 P2PKH input, 2 P2PKH outputs: 10 + 148 + 2*34 = 226.
	pk := p2pkh(1)
	res, err = txbuilder.Build(txbuilder.Params{
		Candidates: []txbuilder.Input{utxo(1, 100_000, pk)},
		Outputs:    []txbuilder.Output{{PkScript: p2pkh(2), Value: 50_000}}, ChangeScript: pk, FeeRate: 1,
	})
	require.NoError(t, err)
	require.Equal(t, 226, res.VSize)
}

func TestDustThreshold(t *testing.T) {
	t.Parallel()

	require.EqualValues(t, 294, txbuilder.DustThreshold(p2wpkh(1)))
	require.EqualValues(t, 330, txbuilder.DustThreshold(p2tr(1)))
	require.EqualValues(t, 546, txbuilder.DustThreshold(p2pkh(1)))
	require.EqualValues(t, 0, txbuilder.DustThreshold([]byte{txscript.OP_RETURN, 1, 2}))
	require.True(t, txbuilder.IsOpReturn([]byte{txscript.OP_RETURN}))
	require.False(t, txbuilder.IsOpReturn(nil))
}

func TestBuildFeeAndChange(t *testing.T) {
	t.Parallel()

	user := p2wpkh(1)
	res, err := txbuilder.Build(txbuilder.Params{
		Candidates:   []txbuilder.Input{utxo(1, 100_000, user)},
		Outputs:      []txbuilder.Output{{PkScript: p2wpkh(2), Value: 40_000}},
		ChangeScript: user,
		FeeRate:      10,
	})
	require.NoError(t, err)

	require.Len(t, res.Outputs, 2)
	require.EqualValues(t, 1410, res.Fee)
	require.EqualValues(t, 100_000-40_000-1410, res.Outputs[1].Value)
	require.Equal(t, user, res.Outputs[1].PkScript)

	var out int64
	for _, o := range res.Outputs {
		out += o.Value
	}

	require.EqualValues(t, 100_000, out+res.Fee, "inputs = outputs + fee")
}

func TestBuildFractionalFeeRateRoundsUp(t *testing.T) {
	t.Parallel()

	user := p2wpkh(1)
	res, err := txbuilder.Build(txbuilder.Params{
		Candidates:   []txbuilder.Input{utxo(1, 100_000, user)},
		Outputs:      []txbuilder.Output{{PkScript: p2wpkh(2), Value: 40_000}},
		ChangeScript: user,
		FeeRate:      2.5,
	})
	require.NoError(t, err)
	require.EqualValues(t, 353, res.Fee) // ceil(141 * 2.5)
}

func TestBuildFeeRateFloor(t *testing.T) {
	t.Parallel()

	user := p2wpkh(1)

	for _, rate := range []provider.FeeRate{0, 0.1, 0.99} {
		res, err := txbuilder.Build(txbuilder.Params{
			Candidates:   []txbuilder.Input{utxo(1, 100_000, user)},
			Outputs:      []txbuilder.Output{{PkScript: p2wpkh(2), Value: 40_000}},
			ChangeScript: user,
			FeeRate:      rate,
		})
		require.NoError(t, err)
		require.EqualValues(t, 141, res.Fee, "rate %v is raised to %v", rate, txbuilder.MinFeeRate)
	}
}

func TestBuildDustChangeGoesToFee(t *testing.T) {
	t.Parallel()

	user, dest := p2wpkh(1), p2wpkh(2)
	// No-change size 10.5 + 68 + 31 = 109.5 -> 110, fee 110 at 1 sat/vB. With change it is 141.
	// Input 40_000 + 110 + 200 leaves 200 after the no-change fee: below the P2WPKH dust of 294.
	res, err := txbuilder.Build(txbuilder.Params{
		Candidates:   []txbuilder.Input{utxo(1, 40_310, user)},
		Outputs:      []txbuilder.Output{{PkScript: dest, Value: 40_000}},
		ChangeScript: user,
		FeeRate:      1,
	})
	require.NoError(t, err)
	require.Equal(t, -1, res.ChangeIndex)
	require.Len(t, res.Outputs, 1)
	require.EqualValues(t, 310, res.Fee, "the 200 sat of dust change is given to the miners")
	require.Equal(t, 110, res.VSize)
}

func TestBuildChangeAtExactlyDust(t *testing.T) {
	t.Parallel()

	user, dest := p2wpkh(1), p2wpkh(2)
	// With change the fee is 141, so 40_000 + 141 + 294 leaves exactly the dust amount.
	res, err := txbuilder.Build(txbuilder.Params{
		Candidates:   []txbuilder.Input{utxo(1, 40_000+141+294, user)},
		Outputs:      []txbuilder.Output{{PkScript: dest, Value: 40_000}},
		ChangeScript: user,
		FeeRate:      1,
	})
	require.NoError(t, err)
	require.Equal(t, 1, res.ChangeIndex)
	require.EqualValues(t, 294, res.Outputs[1].Value)

	// One satoshi less is dust.
	res, err = txbuilder.Build(txbuilder.Params{
		Candidates:   []txbuilder.Input{utxo(1, 40_000+141+293, user)},
		Outputs:      []txbuilder.Output{{PkScript: dest, Value: 40_000}},
		ChangeScript: user,
		FeeRate:      1,
	})
	require.NoError(t, err)
	require.Equal(t, -1, res.ChangeIndex)
	require.EqualValues(t, 141+293, res.Fee)
}

func TestBuildExactSpendWithoutChange(t *testing.T) {
	t.Parallel()

	user, dest := p2wpkh(1), p2wpkh(2)

	res, err := txbuilder.Build(txbuilder.Params{
		Candidates:   []txbuilder.Input{utxo(1, 40_110, user)},
		Outputs:      []txbuilder.Output{{PkScript: dest, Value: 40_000}},
		ChangeScript: user,
		FeeRate:      1,
	})
	require.NoError(t, err)
	require.Equal(t, -1, res.ChangeIndex)
	require.EqualValues(t, 110, res.Fee)
}

func TestBuildInsufficientFunds(t *testing.T) {
	t.Parallel()

	user, dest := p2wpkh(1), p2wpkh(2)
	build := func(have int64, rate provider.FeeRate) error {
		_, err := txbuilder.Build(txbuilder.Params{
			Candidates:   []txbuilder.Input{utxo(1, have, user)},
			Outputs:      []txbuilder.Output{{PkScript: dest, Value: 40_000}},
			ChangeScript: user,
			FeeRate:      rate,
		})

		return err
	}

	require.ErrorIs(t, build(39_999, 1), txbuilder.ErrInsufficientFunds, "less than the outputs")
	require.ErrorIs(t, build(40_000, 1), txbuilder.ErrInsufficientFunds, "nothing left for the fee")
	require.ErrorIs(t, build(40_109, 1), txbuilder.ErrInsufficientFunds, "one satoshi short of the fee")
	require.NoError(t, build(40_110, 1))
	require.ErrorIs(t, build(100_000, 5_000), txbuilder.ErrInsufficientFunds, "fee larger than the funds")

	_, err := txbuilder.Build(txbuilder.Params{
		Outputs: []txbuilder.Output{{PkScript: dest, Value: 40_000}}, ChangeScript: user, FeeRate: 1,
	})
	require.ErrorIs(t, err, txbuilder.ErrInsufficientFunds, "no candidates")
}

func TestBuildSelectsLargestFirst(t *testing.T) {
	t.Parallel()

	user, dest := p2wpkh(1), p2wpkh(2)
	res, err := txbuilder.Build(txbuilder.Params{
		Candidates: []txbuilder.Input{
			utxo(1, 10_000, user), utxo(2, 70_000, user), utxo(3, 30_000, user), utxo(4, 20_000, user),
		},
		Outputs:      []txbuilder.Output{{PkScript: dest, Value: 80_000}},
		ChangeScript: user,
		FeeRate:      1,
	})
	require.NoError(t, err)
	require.Len(t, res.Inputs, 2)
	require.EqualValues(t, 70_000, res.Inputs[0].Utxo.Value)
	require.EqualValues(t, 30_000, res.Inputs[1].Utxo.Value)
	// 2 inputs: 10.5 + 136 + 62 = 208.5 -> 209
	require.Equal(t, 209, res.VSize)
	require.EqualValues(t, 209, res.Fee)
}

func TestBuildIsDeterministic(t *testing.T) {
	t.Parallel()

	user, dest := p2wpkh(1), p2wpkh(2)
	cands := []txbuilder.Input{utxo(1, 5_000, user), utxo(2, 5_000, user), utxo(3, 5_000, user), utxo(4, 5_000, user)}
	reversed := []txbuilder.Input{cands[3], cands[2], cands[1], cands[0]}
	run := func(c []txbuilder.Input) *txbuilder.Result {
		res, err := txbuilder.Build(txbuilder.Params{
			Candidates: c, Outputs: []txbuilder.Output{{PkScript: dest, Value: 7_000}}, ChangeScript: user, FeeRate: 1,
		})
		require.NoError(t, err)

		return res
	}

	require.Equal(t, run(cands), run(reversed))
}

func TestBuildUnconfirmedAndDuplicates(t *testing.T) {
	t.Parallel()

	user, dest := p2wpkh(1), p2wpkh(2)
	unconfirmed := utxo(1, 100_000, user)
	unconfirmed.Utxo.Confirmed = false

	params := txbuilder.Params{
		Candidates:   []txbuilder.Input{unconfirmed},
		Outputs:      []txbuilder.Output{{PkScript: dest, Value: 40_000}},
		ChangeScript: user,
		FeeRate:      1,
	}

	_, err := txbuilder.Build(params)
	require.ErrorIs(t, err, txbuilder.ErrInsufficientFunds)

	params.AllowUnconfirmed = true
	res, err := txbuilder.Build(params)
	require.NoError(t, err)
	require.Len(t, res.Inputs, 1)

	// The same outpoint listed twice is spent once.
	one := utxo(2, 30_000, user)
	params = txbuilder.Params{
		Candidates:   []txbuilder.Input{one, one},
		Outputs:      []txbuilder.Output{{PkScript: dest, Value: 40_000}},
		ChangeScript: user,
		FeeRate:      1,
	}
	_, err = txbuilder.Build(params)
	require.ErrorIs(t, err, txbuilder.ErrInsufficientFunds)
}

func TestBuildDataCarrierOutput(t *testing.T) {
	t.Parallel()

	user, dest := p2wpkh(1), p2wpkh(2)
	data := []byte{txscript.OP_RETURN, 4, 'S', 'K', 'Y', '!'}

	res, err := txbuilder.Build(txbuilder.Params{
		Candidates:   []txbuilder.Input{utxo(1, 100_000, user)},
		Outputs:      []txbuilder.Output{{PkScript: dest, Value: 40_000}, {PkScript: data}},
		ChangeScript: user,
		FeeRate:      1,
	})
	require.NoError(t, err)
	require.Equal(t, 2, res.ChangeIndex)
	require.Equal(t, data, res.Outputs[1].PkScript)
	// 141 + (8 + 1 + 6) data output
	require.Equal(t, 156, res.VSize)

	_, err = txbuilder.Build(txbuilder.Params{
		Candidates:   []txbuilder.Input{utxo(1, 100_000, user)},
		Outputs:      []txbuilder.Output{{PkScript: data, Value: 1}},
		ChangeScript: user,
		FeeRate:      1,
	})
	require.ErrorContains(t, err, "value 0")
}

func TestBuildValidation(t *testing.T) {
	t.Parallel()

	user, dest := p2wpkh(1), p2wpkh(2)
	good := func() txbuilder.Params {
		return txbuilder.Params{
			Candidates:   []txbuilder.Input{utxo(1, 100_000, user)},
			Outputs:      []txbuilder.Output{{PkScript: dest, Value: 40_000}},
			ChangeScript: user,
			FeeRate:      1,
		}
	}

	tests := map[string]struct {
		edit func(p *txbuilder.Params)
		want error
		text string
	}{
		"no outputs":        {func(p *txbuilder.Params) { p.Outputs = nil }, nil, "no outputs"},
		"no change script":  {func(p *txbuilder.Params) { p.ChangeScript = nil }, nil, "change script"},
		"negative rate":     {func(p *txbuilder.Params) { p.FeeRate = -1 }, nil, "fee rate"},
		"NaN rate":          {func(p *txbuilder.Params) { p.FeeRate = provider.FeeRate(math.NaN()) }, nil, "fee rate"},
		"infinite rate":     {func(p *txbuilder.Params) { p.FeeRate = provider.FeeRate(math.Inf(1)) }, nil, "fee rate"},
		"empty out script":  {func(p *txbuilder.Params) { p.Outputs[0].PkScript = nil }, nil, "empty script"},
		"negative output":   {func(p *txbuilder.Params) { p.Outputs[0].Value = -1 }, nil, "invalid value"},
		"output over cap":   {func(p *txbuilder.Params) { p.Outputs[0].Value = 21_000_000*1e8 + 1 }, nil, "invalid value"},
		"dust output":       {func(p *txbuilder.Params) { p.Outputs[0].Value = 293 }, txbuilder.ErrDustOutput, ""},
		"zero output":       {func(p *txbuilder.Params) { p.Outputs[0].Value = 0 }, txbuilder.ErrDustOutput, ""},
		"negative utxo":     {func(p *txbuilder.Params) { p.Candidates[0].Utxo.Value = -5 }, nil, "invalid value"},
		"unsupported input": {func(p *txbuilder.Params) { p.Candidates[0].PkScript = []byte{txscript.OP_TRUE} }, txbuilder.ErrUnsupportedScript, ""},
		"sum over supply": {func(p *txbuilder.Params) {
			p.Outputs = []txbuilder.Output{{PkScript: dest, Value: 21_000_000 * 1e8}, {PkScript: dest, Value: 1000}}
		}, nil, "more than the supply"},
	}

	for name, tt := range tests {
		p := good()
		tt.edit(&p)

		_, err := txbuilder.Build(p)
		require.Error(t, err, name)

		if tt.want != nil {
			require.ErrorIs(t, err, tt.want, name)
		}

		if tt.text != "" {
			require.ErrorContains(t, err, tt.text, name)
		}
	}

	// Exactly the dust threshold is fine.
	p := good()
	p.Outputs[0].Value = 294
	_, err := txbuilder.Build(p)
	require.NoError(t, err)
}

func TestBuildTooLarge(t *testing.T) {
	t.Parallel()

	user, dest := p2pkh(1), p2wpkh(2)
	// 148 vB per P2PKH input: 700 inputs are over the 100,000 vB standard limit.
	cands := make([]txbuilder.Input, 700)
	for i := range cands {
		cands[i] = utxo(i, 1_000, user)
	}

	_, err := txbuilder.Build(txbuilder.Params{
		Candidates: cands, Outputs: []txbuilder.Output{{PkScript: dest, Value: 600_000}}, ChangeScript: user, FeeRate: 1,
	})
	require.ErrorIs(t, err, txbuilder.ErrTooLarge)

	_, err = txbuilder.Build(txbuilder.Params{
		Candidates: cands[:1], ChangeScript: user, FeeRate: 1,
		Outputs: make([]txbuilder.Output, 20_000),
	})
	require.ErrorIs(t, err, txbuilder.ErrTooLarge)
}

func TestBuildFeeRateLimits(t *testing.T) {
	t.Parallel()

	user, dest := p2wpkh(1), p2wpkh(2)
	build := func(rate, maxRate provider.FeeRate) (*txbuilder.Result, error) {
		return txbuilder.Build(txbuilder.Params{
			Candidates:   []txbuilder.Input{utxo(1, 100_000_000, user)},
			Outputs:      []txbuilder.Output{{PkScript: dest, Value: 40_000}},
			ChangeScript: user,
			FeeRate:      rate,
			MaxFeeRate:   maxRate,
		})
	}

	for _, rate := range []provider.FeeRate{1e17, 1e300, 10_000.001, 10_001, provider.FeeRate(math.Inf(1))} {
		res, err := build(rate, 0)
		require.ErrorIs(t, err, txbuilder.ErrFeeRateTooHigh, "rate %v", rate)
		require.Nil(t, res)
	}

	// The default maximum is provider.DefaultMaxFeeRate and is allowed itself.
	res, err := build(provider.DefaultMaxFeeRate, 0)
	require.NoError(t, err)
	require.EqualValues(t, 141*10_000, res.Fee)

	// The maximum can be set, up or down.
	_, err = build(51, 50)
	require.ErrorIs(t, err, txbuilder.ErrFeeRateTooHigh)

	_, err = build(50, 50)
	require.NoError(t, err)

	_, err = build(20_000, 30_000)
	require.NoError(t, err)

	// The maximum applies to the rate actually used, after the MinFeeRate floor: a rate below
	// the floor is raised to it, so a maximum below the floor admits no transaction at all.
	for _, tc := range []struct{ rate, maxRate provider.FeeRate }{
		{0.2, 0.5}, {0, 0.5}, {0.9, 0.99}, {0.5, 0.5},
	} {
		res, err = build(tc.rate, tc.maxRate)
		require.ErrorIs(t, err, txbuilder.ErrFeeRateTooHigh, "rate %v, maximum %v", tc.rate, tc.maxRate)
		require.Nil(t, res)
	}

	// A maximum at the floor admits a rate below it, which is raised to the floor.
	res, err = build(0.2, txbuilder.MinFeeRate)
	require.NoError(t, err)
	require.EqualValues(t, 141, res.Fee)

	// A rate under a maximum this high gives a fee above the supply: it cannot be paid, and
	// nothing overflows.
	_, err = build(1e17, 1e18)
	require.ErrorIs(t, err, txbuilder.ErrInsufficientFunds)

	_, err = build(1, -1)
	require.Error(t, err)

	_, err = build(1, provider.FeeRate(math.NaN()))
	require.Error(t, err)
}

// TestBuildFeeIsCeilOfSizeTimesRate: the fee is ceil(141 vB * rate), with the rate not rounded to
// any unit first, so it is never below the rate nor above the fee at the maximum.
func TestBuildFeeIsCeilOfSizeTimesRate(t *testing.T) {
	t.Parallel()

	user, dest := p2wpkh(1), p2wpkh(2)

	for _, tc := range []struct {
		rate, maxRate provider.FeeRate
		fee           int64
	}{
		{1.234, 0, 174},       // 173.994
		{1.2344, 0, 175},      // 174.0504; rounding the rate to 1.234 gave 174
		{1.2411, 1.2411, 175}, // 174.9951; rounding the rate up to 1.242 gave 176, above the maximum's 175
		{2.007, 0, 283},       // 282.987; 2.007 * 1000 is 2007.0000000000002, rounding it up gave 284
		{1.001, 0, 142},       // 141.141
	} {
		res, err := txbuilder.Build(txbuilder.Params{
			Candidates:   []txbuilder.Input{utxo(1, 100_000, user)},
			Outputs:      []txbuilder.Output{{PkScript: dest, Value: 40_000}},
			ChangeScript: user,
			FeeRate:      tc.rate,
			MaxFeeRate:   tc.maxRate,
		})
		require.NoError(t, err)
		require.Equal(t, 141, res.VSize)
		require.EqualValues(t, tc.fee, res.Fee, "rate %v", tc.rate)
		require.GreaterOrEqual(t, float64(res.Fee), float64(res.VSize)*float64(tc.rate), "rate %v", tc.rate)
	}
}

// TestBuildPlanWithChangeStaysStandard: a plan whose change output would make the transaction
// larger than the standard limit is refused rather than returned.
func TestBuildPlanWithChangeStaysStandard(t *testing.T) {
	t.Parallel()

	in, dest := p2pkh(1), p2wpkh(2)
	// 10 + 148 + 31 + (8 + 3 + len) = 99,990 without change, 100,021 with it.
	big := append([]byte{txscript.OP_RETURN}, make([]byte, 99_789)...)

	res, err := txbuilder.Build(txbuilder.Params{
		Candidates:   []txbuilder.Input{utxo(1, 1_000_000, in)},
		Outputs:      []txbuilder.Output{{PkScript: dest, Value: 40_000}, {PkScript: big}},
		ChangeScript: dest,
		FeeRate:      1,
	})
	require.ErrorIs(t, err, txbuilder.ErrTooLarge)
	require.Nil(t, res)

	// With no room for change worth keeping the plan without it is fine.
	res, err = txbuilder.Build(txbuilder.Params{
		Candidates:   []txbuilder.Input{utxo(1, 40_000+99_990+100, in)},
		Outputs:      []txbuilder.Output{{PkScript: dest, Value: 40_000}, {PkScript: big}},
		ChangeScript: dest,
		FeeRate:      1,
	})
	require.NoError(t, err)
	require.LessOrEqual(t, res.VSize, txbuilder.MaxStandardVSize)
	require.Equal(t, -1, res.ChangeIndex)
}

// TestBuildManyInputsCountsVarint checks the input count takes 3 bytes from 253 inputs on.
func TestBuildManyInputsCountsVarint(t *testing.T) {
	t.Parallel()

	user, dest := p2wpkh(1), p2wpkh(2)

	cands := make([]txbuilder.Input, 300)

	for i := range cands {
		cands[i] = utxo(i, 1_000, user)
	}

	res, err := txbuilder.Build(txbuilder.Params{
		Candidates: cands, Outputs: []txbuilder.Output{{PkScript: dest, Value: 270_000}}, ChangeScript: user, FeeRate: 1,
	})
	require.NoError(t, err)

	n := len(res.Inputs)
	require.Greater(t, n, 252)
	// 10.5 + 68n + 31 + 31 (change, if any) + 2 extra count bytes, rounded up
	outs := 31
	if res.ChangeIndex >= 0 {
		outs += 31
	}

	require.Equal(t, (42+272*n+(outs+2)*4+3)/4, res.VSize)
}
