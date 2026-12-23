package indexer

import (
	"errors"
	"fmt"
	"slices"

	"github.com/btcsuite/btcd/wire/v2"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/runes"
)

var (
	// ErrInvalidEtching is the cause of a fatal error when the transaction at the place of the
	// configured rune id does not etch a rune that can be tracked: the id is wrong, the runestone is a
	// cenotaph, there is no premine, or anyone can mint the rune.
	ErrInvalidEtching = errors.New("the configured rune id is not the etching of a rune with a fixed supply")
	// ErrEtchingReplaced is the cause of a fatal error, under any DeepReorgPolicy, when a reorg replaces
	// the confirmed block of the etching: the rune has to be looked up in ord again.
	ErrEtchingReplaced = errors.New("the block with the etching of the tracked rune was replaced")
	// ErrMisplacedRunes is the cause of a non-fatal alert: the tracked rune arrived at an address of
	// interest that is not a bridging address, as the fee address.
	ErrMisplacedRunes = errors.New("runes arrived at an address that must not hold them")
)

// RuneTrackerConfig says which rune the indexer follows. It has to be a rune with a fixed supply: all
// of it is premined and nobody can mint more. Whether the etching was accepted (the name was free and
// committed to) is not checked, so take the id from ord, once the etching is too deep for a reorg.
type RuneTrackerConfig struct {
	// ID is the place of the etching. BlockIndexerConfig.StartHeight must not be above it.
	ID runes.RuneID `json:"id"`
	// BridgingAddresses are the addresses of interest that hold the rune. Runes that arrive at another
	// address of interest raise an alert (ErrMisplacedRunes).
	BridgingAddresses []string `json:"bridgingAddresses"`
}

// RuneRules is a RuneTrackerConfig as the database uses it.
type RuneRules struct {
	ID runes.RuneID
	// BridgingScripts are the scriptPubKeys of the bridging addresses.
	BridgingScripts map[string]struct{}
}

// RuneOutput is an amount of the tracked rune at an output.
type RuneOutput struct {
	Vout   uint32        `json:"vout"`
	Amount runes.Uint128 `json:"amount"`
}

// TxRunes is what a transaction does with the tracked rune.
type TxRunes struct {
	// Outputs are the outputs that receive the rune: what is really allocated to them, whatever the
	// runestone claims.
	Outputs []RuneOutput `json:"outputs,omitempty"`
	// Burned is the amount that is lost.
	Burned runes.Uint128 `json:"burned,omitzero"`
	// ForeignRunes are the other runes that an edict of the transaction sends to a bridging address.
	// Their balances are not tracked, so this is a claim: there may be less of them, or none, and runes
	// that arrive without an edict are not listed.
	ForeignRunes []runes.RuneID `json:"foreignRunes,omitempty"`
}

// RuneOutpoint is an unspent output, at any address, that carries the tracked rune.
type RuneOutpoint struct {
	TxID   Hash          `json:"txid"`
	Vout   uint32        `json:"vout"`
	Amount runes.Uint128 `json:"amount"`
	// Height is the height of the block that created the output.
	Height int64 `json:"height"`
}

// Outpoint returns the outpoint of the output.
func (o *RuneOutpoint) Outpoint() Outpoint {
	return Outpoint{TxID: o.TxID, Vout: o.Vout}
}

// RuneState is the supply of the tracked rune at the end of a block.
type RuneState struct {
	Supply runes.Uint128 `json:"supply"`
	Burned runes.Uint128 `json:"burned"`
}

// RuneDatabase is the read API of the tracked rune. A database that implements it follows the rune of
// ConfirmedBlockUpdate.Rune.
type RuneDatabase interface {
	// GetRuneState returns the supply as of the end of the confirmed block asOfHeight. ErrNotFound is
	// returned for a height before the etching; the errors for other heights are those of GetUTXOs.
	GetRuneState(asOfHeight int64) (*RuneState, error)
	// GetRuneStateAndUTXOs returns GetRuneState and GetUTXOs of the same chain: no block is stored or
	// reverted between the two.
	GetRuneStateAndUTXOs(asOfHeight int64) (*RuneState, []*UTXO, error)
	// GetRuneOutpoints returns the outputs that carry the rune at the latest confirmed block, sorted
	// as GetUTXOs.
	GetRuneOutpoints() ([]*RuneOutpoint, error)
}

// RuneSupply says where the tracked rune is: Supply = Burned + Bridging + Circulating.
type RuneSupply struct {
	Supply      runes.Uint128 `json:"supply"`
	Burned      runes.Uint128 `json:"burned"`
	Bridging    runes.Uint128 `json:"bridging"`
	Circulating runes.Uint128 `json:"circulating"`
}

// GetRuneSupply returns the supply as of the end of the confirmed block asOfHeight. Runes at an address
// of interest that is not in bridgingAddresses count as circulating.
func GetRuneSupply(db RuneDatabase, bridgingAddresses []string, asOfHeight int64) (*RuneSupply, error) {
	state, utxos, err := db.GetRuneStateAndUTXOs(asOfHeight)
	if err != nil {
		return nil, err
	}

	result := &RuneSupply{Supply: state.Supply, Burned: state.Burned}
	fits := true

	for _, utxo := range utxos {
		if fits && slices.Contains(bridgingAddresses, utxo.Address) {
			result.Bridging, fits = result.Bridging.Add(utxo.Runes)
		}
	}

	rest, burnedFits := state.Supply.Sub(state.Burned)
	circulating, bridgingFits := rest.Sub(result.Bridging)

	if !fits || !burnedFits || !bridgingFits {
		return nil, fmt.Errorf("the rune balances do not add up at %d: supply %s, burned %s, bridging %s",
			asOfHeight, state.Supply, state.Burned, result.Bridging)
	}

	result.Circulating = circulating

	return result, nil
}

// Etches tells if the transaction is at the place of the tracked rune id.
func (r *RuneRules) Etches(tx *Tx) bool {
	return tx.Height >= 0 && uint64(tx.Height) == r.ID.Block && tx.Index == r.ID.Tx
}

// Apply returns where the tracked rune goes in a transaction, given the amounts at its inputs, and the
// supply when the transaction etches the rune. It returns nil when the transaction neither has the rune
// nor sends other runes to a bridging address.
func (r *RuneRules) Apply(tx *Tx, inputs map[Outpoint]runes.Uint128) (*TxRunes, runes.Uint128, error) {
	msg := wire.NewMsgTx(wire.TxVersion)
	balances := make(map[wire.OutPoint]runes.Balances, len(inputs))

	for _, in := range tx.Inputs {
		op := wire.OutPoint{Hash: in.TxID, Index: in.Vout}
		msg.AddTxIn(wire.NewTxIn(&op, nil, nil))

		if amount := inputs[Outpoint{TxID: in.TxID, Vout: in.Vout}]; !amount.IsZero() {
			balances[op] = runes.Balances{r.ID: amount}
		}
	}

	for _, out := range tx.Outputs {
		msg.AddTxOut(wire.NewTxOut(out.Value, out.PkScript))
	}

	var effects runes.ChainEffects
	if r.Etches(tx) {
		effects.Etched = &r.ID
	}

	// The other runes of the inputs are not known. They do not matter: how one rune is allocated does
	// not depend on another.
	allocation, err := runes.Simulate(msg, balances, effects)
	if err != nil {
		return nil, runes.Uint128{}, fmt.Errorf("runes of tx %s: %w", tx.TxID, err)
	}

	var supply runes.Uint128

	if effects.Etched != nil {
		stone := allocation.Runestone
		if stone == nil || stone.Etching == nil || openToMints(stone.Etching.Terms) ||
			stone.Etching.Premine == nil || stone.Etching.Premine.IsZero() {
			return nil, runes.Uint128{}, fmt.Errorf("%w: %s is tx %s", ErrInvalidEtching, r.ID, tx.TxID)
		}

		supply = *stone.Etching.Premine
	}

	result := &TxRunes{Burned: allocation.Burned[r.ID], ForeignRunes: r.foreignRunes(tx, allocation.Runestone)}

	for vout, balance := range allocation.Outputs {
		if amount := balance[r.ID]; !amount.IsZero() {
			result.Outputs = append(result.Outputs, RuneOutput{Vout: uint32(vout), Amount: amount})
		}
	}

	if len(result.Outputs) == 0 && result.Burned.IsZero() && len(result.ForeignRunes) == 0 {
		return nil, supply, nil
	}

	return result, supply, nil
}

// openToMints tells if the terms allow a mint. Without a cap, or with a cap of 0, they allow none.
func openToMints(terms *runes.Terms) bool {
	return terms != nil && terms.Cap != nil && !terms.Cap.IsZero()
}

func (r *RuneRules) isBridging(script []byte) bool {
	_, ok := r.BridgingScripts[string(script)]

	return ok
}

func (r *RuneRules) foreignRunes(tx *Tx, stone *runes.Runestone) []runes.RuneID {
	if stone == nil {
		return nil
	}

	paysBridge := slices.ContainsFunc(tx.Outputs, func(out TxOutput) bool { return r.isBridging(out.PkScript) })
	if !paysBridge {
		return nil
	}

	var result []runes.RuneID

	for _, edict := range stone.Edicts {
		id := edict.ID

		// 0:0 is the rune that the transaction itself etches
		if id == (runes.RuneID{}) {
			if stone.Etching == nil {
				continue
			}

			id = runes.RuneID{Block: uint64(tx.Height), Tx: tx.Index} //nolint:gosec // heights are not negative
		}

		if id == r.ID {
			continue
		}

		// the number of outputs means all of them
		if int(edict.Output) == len(tx.Outputs) || r.isBridging(tx.Outputs[edict.Output].PkScript) {
			result = append(result, id)
		}
	}

	slices.SortFunc(result, runes.RuneID.Compare)

	return slices.Compact(result)
}
