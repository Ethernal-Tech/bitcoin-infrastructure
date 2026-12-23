package runes

import (
	"math/big"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

var (
	spendable = []byte{txscript.OP_1}
	burning   = []byte{txscript.OP_RETURN}
	runeA     = RuneID{100, 1}
	runeB     = RuneID{200, 2}
)

// inputsWith returns the inputs of a transaction, one for each of the balances.
func inputsWith(tx *wire.MsgTx, balances ...Balances) map[wire.OutPoint]Balances {
	inputs := make(map[wire.OutPoint]Balances, len(balances))

	for i, b := range balances {
		op := wire.NewOutPoint(&chainhash.Hash{byte(i + 1)}, uint32(i))
		tx.AddTxIn(wire.NewTxIn(op, nil, nil))
		inputs[*op] = b
	}

	return inputs
}

func mustScript(t *testing.T, stone Runestone) []byte {
	t.Helper()

	script, err := stone.Script()
	require.NoError(t, err)

	return script
}

func TestSimulate(t *testing.T) {
	t.Parallel()

	const outputs = 4 // two spendable, a burning one and the runestone

	var (
		a       = func(v uint64) Balances { return Balances{runeA: u(v)} }
		edict   = func(amount uint64, output uint32) Edict { return Edict{ID: runeA, Amount: u(amount), Output: output} }
		edicts  = func(list ...Edict) *Runestone { return &Runestone{Edicts: list} }
		pointer = func(output uint32, list ...Edict) *Runestone { return &Runestone{Edicts: list, Pointer: &output} }
		own     = Edict{Amount: u(4), Output: 1} // the rune that the transaction etches
	)

	for name, tc := range map[string]struct {
		stone   *Runestone
		inputs  []Balances
		effects ChainEffects
		first   Balances
		second  Balances
		burned  Balances
	}{
		"no edicts: first spendable output": {stone: &Runestone{}, inputs: []Balances{a(10)}, first: a(10)},
		"inputs are summed": {
			stone: &Runestone{}, inputs: []Balances{a(10), nil, {runeA: u(5), runeB: u(1)}}, first: Balances{runeA: u(15), runeB: u(1)},
		},
		"edict and rest":                     {stone: edicts(edict(3, 1)), inputs: []Balances{a(10)}, first: a(7), second: a(3)},
		"edict above the balance is reduced": {stone: edicts(edict(11, 1)), inputs: []Balances{a(10)}, second: a(10)},
		"edict without any balance":          {stone: edicts(edict(1_000_000, 1)), inputs: []Balances{{runeB: u(1)}}, first: Balances{runeB: u(1)}},
		"later edict gets what is left":      {stone: edicts(edict(8, 1), edict(8, 0)), inputs: []Balances{a(10)}, first: a(2), second: a(8)},
		"amount 0 is all that is left":       {stone: edicts(edict(4, 0), edict(0, 1), edict(1, 0)), inputs: []Balances{a(10)}, first: a(4), second: a(6)},
		"edict to an OP_RETURN burns":        {stone: edicts(edict(3, 2)), inputs: []Balances{a(10)}, first: a(7), burned: a(3)},
		"edict to the runestone burns":       {stone: edicts(edict(0, 3)), inputs: []Balances{a(10)}, burned: a(10)},
		"pointer":                            {stone: pointer(1), inputs: []Balances{a(10)}, second: a(10)},
		"pointer gets only the rest":         {stone: pointer(1, edict(3, 0)), inputs: []Balances{a(10)}, first: a(3), second: a(7)},
		"pointer to an OP_RETURN burns":      {stone: pointer(2, edict(3, 0)), inputs: []Balances{a(10)}, first: a(3), burned: a(7)},
		"every output":                       {stone: pointer(2, edict(3, outputs)), inputs: []Balances{a(10)}, first: a(3), second: a(3), burned: a(4)},
		"every output until it is used up":   {stone: edicts(edict(6, outputs)), inputs: []Balances{a(10)}, first: a(6), second: a(4)},
		"every output, more than there is":   {stone: edicts(edict(60, outputs)), inputs: []Balances{a(10)}, first: a(10)},
		"every output, equal parts":          {stone: edicts(edict(0, outputs)), inputs: []Balances{a(11)}, first: a(6), second: a(5)},
		"every output, less than one each":   {stone: edicts(edict(0, outputs)), inputs: []Balances{a(1)}, first: a(1)},
		"every output after an edict": {
			stone: edicts(edict(1, 1), edict(2, outputs), edict(0, outputs)), inputs: []Balances{a(10)}, first: a(5), second: a(5),
		},
		"etching": {
			stone: &Runestone{Edicts: []Edict{own}, Etching: &Etching{Premine: ptr(u(9))}}, inputs: []Balances{a(1)},
			effects: ChainEffects{Etched: &runeB}, first: Balances{runeA: u(1), runeB: u(5)}, second: Balances{runeB: u(4)},
		},
		"etching that is not accepted": {
			stone: &Runestone{Edicts: []Edict{own}, Etching: &Etching{Premine: ptr(u(9))}}, inputs: []Balances{a(1)}, first: a(1),
		},
		"mint": {
			stone: &Runestone{Mint: &runeA, Edicts: []Edict{edict(0, 1)}}, inputs: []Balances{a(1)},
			effects: ChainEffects{Minted: u(5)}, second: a(6),
		},
		"mint that is not open":    {stone: &Runestone{Mint: &runeA}, inputs: []Balances{a(1)}, first: a(1)},
		"effects without a reason": {stone: &Runestone{}, effects: ChainEffects{Etched: &runeB, Minted: u(5)}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			tx := txWith(spendable, spendable, burning, mustScript(t, *tc.stone))
			result, err := Simulate(tx, inputsWith(tx, tc.inputs...), tc.effects)
			require.NoError(t, err)
			require.Nil(t, result.Cenotaph)
			require.Equal(t, []Balances{tc.first, tc.second, nil, nil}, result.Outputs)

			if tc.burned == nil {
				tc.burned = Balances{}
			}

			require.Equal(t, tc.burned, result.Burned)
		})
	}
}

func TestSimulateWithoutRunestone(t *testing.T) {
	t.Parallel()

	tx := txWith(burning, spendable, spendable)
	result, err := Simulate(tx, inputsWith(tx, Balances{runeA: u(3)}), ChainEffects{})
	require.NoError(t, err)
	require.Equal(t, &Allocation{Outputs: []Balances{nil, {runeA: u(3)}, nil}, Burned: Balances{}}, result)

	// nowhere to go
	for _, scripts := range [][][]byte{{}, {burning}, {burning, mustScript(t, Runestone{})}} {
		tx = txWith(scripts...)
		result, err = Simulate(tx, inputsWith(tx, Balances{runeA: u(3)}), ChainEffects{})
		require.NoError(t, err)
		require.Equal(t, Balances{runeA: u(3)}, result.Burned)
	}

	// an empty script can be spent
	tx = txWith(nil)
	result, err = Simulate(tx, inputsWith(tx, Balances{runeA: u(3)}), ChainEffects{})
	require.NoError(t, err)
	require.Equal(t, []Balances{{runeA: u(3)}}, result.Outputs)
}

func TestSimulateSpreadWithoutOutputs(t *testing.T) {
	t.Parallel()

	for _, amount := range []uint64{0, 1} {
		tx := txWith(mustScript(t, Runestone{Edicts: []Edict{{ID: runeA, Amount: u(amount), Output: 1}}}))
		result, err := Simulate(tx, inputsWith(tx, Balances{runeA: u(3)}), ChainEffects{})
		require.NoError(t, err)
		require.Equal(t, Balances{runeA: u(3)}, result.Burned)
	}
}

func TestSimulateCenotaph(t *testing.T) {
	t.Parallel()

	// a valid edict, and an unknown even tag; the mint is counted and burned, the etching gives nothing
	payload := payloadOf(ints(tagFlags, flagEtching, tagPremine, 9, tagMint, 200, tagMint, 2, 126, 0, tagBody, 100, 1, 5, 0)...)
	tx := txWith(spendable, stoneScript(push(payload...)))
	inputs := inputsWith(tx, Balances{runeA: u(10)}, Balances{runeB: u(1)})

	result, err := Simulate(tx, inputs, ChainEffects{Etched: &RuneID{300, 3}, Minted: u(7)})
	require.NoError(t, err)
	require.Equal(t, &Allocation{
		Outputs:  make([]Balances, 2),
		Burned:   Balances{runeA: u(10), runeB: u(8)},
		Cenotaph: &Cenotaph{Flaw: FlawUnrecognizedEvenTag, Mint: &runeB},
	}, result)
}

func TestSimulateOverflow(t *testing.T) {
	t.Parallel()

	most := Balances{runeA: maxUint128}

	tx := txWith(spendable)
	_, err := Simulate(tx, inputsWith(tx, most, Balances{runeA: u(1)}), ChainEffects{})
	require.ErrorIs(t, err, ErrSupplyOverflow)

	for _, stone := range []Runestone{{Mint: &runeA}, {Etching: &Etching{Premine: ptr(u(1))}}} {
		tx = txWith(spendable, mustScript(t, stone))
		_, err = Simulate(tx, inputsWith(tx, most), ChainEffects{Etched: &runeA, Minted: u(1)})
		require.ErrorIs(t, err, ErrSupplyOverflow)
	}
}

// reference is index_runes of ord's rune_updater.rs step by step, without what Simulate does to be
// faster. Amounts are big integers, so that it shares no arithmetic with Simulate either.
func reference(tx *wire.MsgTx, balances []Balances, effects ChainEffects) (outputs []map[RuneID]string, burned map[RuneID]string) {
	type amounts map[RuneID]*big.Int

	add := func(to amounts, id RuneID, amount *big.Int) {
		if to[id] == nil {
			to[id] = new(big.Int)
		}

		to[id].Add(to[id], amount)
	}

	unallocated, burnedAmounts := amounts{}, amounts{}
	allocated := make([]amounts, len(tx.TxOut))

	for i := range allocated {
		allocated[i] = amounts{}
	}

	for _, b := range balances {
		for id, amount := range b {
			add(unallocated, id, amount.Big())
		}
	}

	stone, cenotaph := Decipher(tx)
	isBurning := func(i int) bool {
		return len(tx.TxOut[i].PkScript) > 0 && tx.TxOut[i].PkScript[0] == txscript.OP_RETURN
	}

	if stone != nil && stone.Mint != nil {
		add(unallocated, *stone.Mint, effects.Minted.Big())
	}

	if cenotaph != nil && cenotaph.Mint != nil {
		add(unallocated, *cenotaph.Mint, effects.Minted.Big())
	}

	if stone != nil {
		if stone.Etching != nil && effects.Etched != nil && stone.Etching.Premine != nil {
			add(unallocated, *effects.Etched, stone.Etching.Premine.Big())
		}

		for _, edict := range stone.Edicts {
			id := edict.ID
			if id == (RuneID{}) {
				if effects.Etched == nil {
					continue
				}

				id = *effects.Etched
			}

			balance := unallocated[id]
			if balance == nil {
				continue
			}

			allocate := func(amount *big.Int, output int) {
				if amount.Cmp(balance) > 0 {
					amount = balance
				}

				amount = new(big.Int).Set(amount)
				balance.Sub(balance, amount)
				add(allocated[output], id, amount)
			}

			if int(edict.Output) < len(tx.TxOut) {
				if edict.Amount.IsZero() {
					allocate(balance, int(edict.Output))
				} else {
					allocate(edict.Amount.Big(), int(edict.Output))
				}

				continue
			}

			var destinations []int

			for i := range tx.TxOut {
				if !isBurning(i) {
					destinations = append(destinations, i)
				}
			}

			if len(destinations) == 0 {
				continue
			}

			quo, rem := new(big.Int).QuoRem(balance, big.NewInt(int64(len(destinations))), new(big.Int))

			for i, output := range destinations {
				switch {
				case !edict.Amount.IsZero():
					allocate(edict.Amount.Big(), output)
				case int64(i) < rem.Int64():
					allocate(new(big.Int).Add(quo, big.NewInt(1)), output)
				default:
					allocate(quo, output)
				}
			}
		}
	}

	rest := slices.IndexFunc(tx.TxOut, func(out *wire.TxOut) bool { return len(out.PkScript) == 0 || out.PkScript[0] != txscript.OP_RETURN })
	if stone != nil && stone.Pointer != nil {
		rest = int(*stone.Pointer)
	}

	for id, amount := range unallocated {
		if cenotaph != nil || rest < 0 {
			add(burnedAmounts, id, amount)
		} else {
			add(allocated[rest], id, amount)
		}
	}

	finish := func(from amounts) map[RuneID]string {
		result := map[RuneID]string{}

		for id, amount := range from {
			if amount.Sign() != 0 {
				result[id] = amount.String()
			}
		}

		return result
	}

	for i, a := range allocated {
		if isBurning(i) {
			for id, amount := range a {
				add(burnedAmounts, id, amount)
			}

			a = nil
		}

		outputs = append(outputs, finish(a))
	}

	return outputs, finish(burnedAmounts)
}

func TestSimulateMatchesReference(t *testing.T) {
	t.Parallel()

	var (
		ids       = []RuneID{runeA, runeB, {100, 5}, {}}
		etched    = RuneID{900, 9}
		cenotaphs int
		amount    = func() Uint128 {
			if rand.IntN(4) == 0 {
				return Uint128{}
			}

			// 120 bits at most: the sums of a case fit
			return Uint128{Hi: rand.Uint64() >> (8 + rand.IntN(57)), Lo: rand.Uint64() >> rand.IntN(65)}
		}
	)

	for range 50_000 {
		tx := txWith()

		for range rand.IntN(6) {
			tx.AddTxOut(wire.NewTxOut(0, [][]byte{spendable, spendable, burning, nil}[rand.IntN(4)]))
		}

		var (
			effects ChainEffects
			stone   Runestone
			count   = len(tx.TxOut) + 1
		)

		for range rand.IntN(8) {
			// half of the edicts go to every output
			output := count
			if rand.IntN(2) == 0 {
				output = rand.IntN(count)
			}

			edict := Edict{ID: ids[rand.IntN(len(ids))], Amount: amount(), Output: uint32(output)}
			if rand.IntN(2) == 0 {
				edict.Amount = u(uint64(rand.IntN(10)))
			}

			stone.Edicts = append(stone.Edicts, edict)
		}

		if rand.IntN(3) == 0 {
			stone.Pointer = ptr(uint32(rand.IntN(count)))
		}

		if rand.IntN(4) == 0 {
			stone.Mint, effects.Minted = &ids[rand.IntN(3)], amount()
		}

		if rand.IntN(4) == 0 {
			stone.Etching = &Etching{Premine: ptr(amount())}

			if rand.IntN(4) != 0 {
				effects.Etched = &etched
			}
		}

		if rand.IntN(5) != 0 {
			script := mustScript(t, stone)

			if rand.IntN(10) == 0 {
				script[rand.IntN(len(script))] ^= 1 << rand.IntN(8) // often a cenotaph
			}

			tx.AddTxOut(wire.NewTxOut(0, script))
			last := len(tx.TxOut) - 1
			other := rand.IntN(len(tx.TxOut))
			tx.TxOut[last], tx.TxOut[other] = tx.TxOut[other], tx.TxOut[last]
		}

		balances := make([]Balances, rand.IntN(4))
		for i := range balances {
			balances[i] = Balances{}

			for _, id := range ids[:3] {
				a := amount()
				if rand.IntN(2) == 0 {
					a = u(uint64(rand.IntN(40)))
				}

				if !a.IsZero() {
					balances[i][id] = a
				}
			}
		}

		result, err := Simulate(tx, inputsWith(tx, balances...), effects)
		require.NoError(t, err)

		if result.Cenotaph != nil {
			cenotaphs++
		}

		text := func(b Balances) map[RuneID]string {
			result := map[RuneID]string{}

			for id, amount := range b {
				require.False(t, amount.IsZero())
				result[id] = amount.String()
			}

			return result
		}

		outputs, burned := reference(tx, balances, effects)
		require.Equal(t, burned, text(result.Burned))
		require.Len(t, result.Outputs, len(outputs))

		for i := range outputs {
			require.Equal(t, outputs[i], text(result.Outputs[i]), "output %d of %+v", i, result.Runestone)
		}
	}

	require.NotZero(t, cenotaphs)
}

// A transaction of the largest size with an edict to every output in each of its many edicts must not
// take a step for every pair of edict and output.
func TestSimulateManyEdictsToManyOutputs(t *testing.T) {
	t.Parallel()

	const count = 50_000

	tx := txWith(stoneScript([]byte{txscript.OP_PUSHDATA4, 0, 0, 0, 0}))
	for range count {
		tx.AddTxOut(wire.NewTxOut(0, spendable))
	}

	payload := payloadOf(ints(tagBody, runeA.Block, uint64(runeA.Tx), 1, count+1)...)
	for range count - 1 {
		payload = append(payload, payloadOf(ints(0, 0, 1, count+1)...)...)
	}

	n := len(payload)
	tx.TxOut[0].PkScript = stoneScript([]byte{txscript.OP_PUSHDATA4, byte(n), byte(n >> 8), byte(n >> 16), 0}, payload)

	result, err := Simulate(tx, inputsWith(tx, Balances{runeA: Uint128{Hi: 1}}), ChainEffects{})
	require.NoError(t, err)
	require.Len(t, result.Runestone.Edicts, count)
	require.Equal(t, u(count), result.Outputs[count][runeA])
}

// The same with a rune for each edict, and only one unit of each: nothing is left for most outputs.
func TestSimulateManyRunesToManyOutputs(t *testing.T) {
	t.Parallel()

	const count = 50_000

	var (
		edicts   = make([]Edict, count)
		balances = make(Balances, count)
	)

	for i := range edicts {
		id := RuneID{uint64(i + 1), 0}
		edicts[i] = Edict{ID: id, Amount: u(1), Output: count + 1}
		balances[id] = u(1)
	}

	tx := txWith(mustScript(t, Runestone{Edicts: edicts}))
	for range count {
		tx.AddTxOut(wire.NewTxOut(0, spendable))
	}

	start := time.Now().UTC()
	result, err := Simulate(tx, inputsWith(tx, balances), ChainEffects{})
	require.NoError(t, err)
	require.Less(t, time.Since(start), 10*time.Second, "a step for every pair of edict and output")
	require.Equal(t, balances, result.Outputs[1])
	require.Nil(t, result.Outputs[2])
}

func FuzzSimulate(f *testing.F) {
	f.Add(payloadOf(ints(tagPointer, 1, tagBody, 100, 1, 5, 0, 0, 0, 0, 3)...))
	f.Add(payloadOf(ints(tagFlags, 7, tagRune, 9, tagPremine, 8, tagAmount, 14, tagCap, 11, tagMint, 100, tagMint, 1)...))
	f.Add(payloadOf(ints(126, 0)...))

	f.Fuzz(func(t *testing.T, payload []byte) {
		n := len(payload)
		if n > 0xffff {
			t.Skip()
		}

		tx := txWith(spendable, stoneScript([]byte{txscript.OP_PUSHDATA2, byte(n), byte(n >> 8)}, payload), spendable)
		inputs := inputsWith(tx, Balances{runeA: u(1000), runeB: maxUint128})

		result, err := Simulate(tx, inputs, ChainEffects{})
		require.NoError(t, err)

		// nothing is created and nothing gets lost
		total := map[RuneID]*big.Int{runeA: new(big.Int), runeB: new(big.Int)}

		for _, b := range append(result.Outputs, result.Burned) {
			for id, amount := range b {
				require.Contains(t, total, id)
				total[id].Add(total[id], amount.Big())
			}
		}

		require.Equal(t, "1000", total[runeA].String())
		require.Equal(t, maxUint128.String(), total[runeB].String())

		if result.Runestone == nil {
			require.NotNil(t, result.Cenotaph)

			return
		}

		// what is read can be written, and is read the same
		script, err := result.Runestone.Script()
		require.NoError(t, err)

		again, cenotaph := Decipher(txWith(spendable, script, spendable))
		require.Nil(t, cenotaph)

		slices.SortStableFunc(result.Runestone.Edicts, func(a, b Edict) int { return a.ID.Compare(b.ID) })
		require.Equal(t, result.Runestone, again)
	})
}
