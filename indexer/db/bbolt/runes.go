package bbolt

import (
	"encoding/json"
	"fmt"

	bolt "go.etcd.io/bbolt"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/runes"
)

var _ indexer.RuneDatabase = (*BBoltDatabase)(nil)

// GetRuneState implements indexer.RuneDatabase.
func (bd *BBoltDatabase) GetRuneState(asOfHeight int64) (*indexer.RuneState, error) {
	var state *indexer.RuneState

	err := bd.db.View(func(tx *bolt.Tx) (err error) {
		state, err = etchedStateAt(tx, asOfHeight)

		return err
	})
	if err != nil {
		return nil, err
	}

	return state, nil
}

// GetRuneStateAndUTXOs implements indexer.RuneDatabase.
func (bd *BBoltDatabase) GetRuneStateAndUTXOs(asOfHeight int64) (*indexer.RuneState, []*indexer.UTXO, error) {
	var (
		state *indexer.RuneState
		utxos []*indexer.UTXO
	)

	err := bd.db.View(func(tx *bolt.Tx) (err error) {
		if state, err = etchedStateAt(tx, asOfHeight); err != nil {
			return err
		}

		utxos, err = utxosAt(tx, "", asOfHeight)

		return err
	})
	if err != nil {
		return nil, nil, err
	}

	return state, utxos, nil
}

// GetRuneOutpoints implements indexer.RuneDatabase.
func (bd *BBoltDatabase) GetRuneOutpoints() ([]*indexer.RuneOutpoint, error) {
	result := []*indexer.RuneOutpoint{}

	err := bd.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(runeOutpointsBucket).ForEach(func(_, v []byte) error {
			var outpoint indexer.RuneOutpoint
			if err := json.Unmarshal(v, &outpoint); err != nil {
				return fmt.Errorf("decode rune outpoint: %w", err)
			}

			result = append(result, &outpoint)

			return nil
		})
	})
	if err != nil {
		return nil, err
	}

	return result, nil
}

// etchedStateAt is runeStateAt for a confirmed height at which the rune has to be etched.
func etchedStateAt(tx *bolt.Tx, height int64) (*indexer.RuneState, error) {
	if err := checkIndexed(tx, height); err != nil {
		return nil, err
	}

	state, err := runeStateAt(tx, height)
	if err == nil && state == nil {
		return nil, fmt.Errorf("%w: the rune is not etched at %d", indexer.ErrNotFound, height)
	}

	return state, err
}

// runeStateAt returns the state at the end of the block at height, nil before the etching. A row is
// only stored for a block that changes the state.
func runeStateAt(tx *bolt.Tx, height int64) (*indexer.RuneState, error) {
	cursor := tx.Bucket(runeStatesBucket).Cursor()

	var data []byte
	if k, _ := cursor.Seek(heightKey(height + 1)); k == nil {
		_, data = cursor.Last()
	} else {
		_, data = cursor.Prev()
	}

	if data == nil {
		return nil, nil //nolint:nilnil // not etched yet is not an error here
	}

	var state indexer.RuneState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("decode rune state: %w", err)
	}

	return &state, nil
}

// applyRunes follows the tracked rune through the transactions of the block, and sets the runes of the
// transactions and of the created outputs.
func applyRunes(tx *bolt.Tx, update *indexer.ConfirmedBlockUpdate) error {
	height := update.Block.Height

	state, err := runeStateAt(tx, height)
	if err != nil {
		return err
	}

	var (
		amounts = make(map[indexer.Outpoint]runes.Uint128)
		changed bool
	)

	for _, t := range update.Txs {
		inputs, err := spendRunes(tx, t, height)
		if err != nil {
			return err
		}

		result, supply, err := update.Rune.Apply(t, inputs)
		if err != nil {
			return err
		}

		if update.Rune.Etches(t) {
			state, changed = &indexer.RuneState{Supply: supply}, true
		}

		t.Runes = result
		if result == nil {
			continue
		}

		if !result.Burned.IsZero() {
			burned, fits := state.Burned.Add(result.Burned)
			if !fits {
				return fmt.Errorf("%w: burned", runes.ErrSupplyOverflow)
			}

			state.Burned, changed = burned, true
		}

		for _, out := range result.Outputs {
			created := &indexer.RuneOutpoint{TxID: t.TxID, Vout: out.Vout, Amount: out.Amount, Height: height}
			amounts[created.Outpoint()] = out.Amount

			if err := put(tx.Bucket(runeOutpointsBucket), outpointKey(created.Outpoint()), created); err != nil {
				return err
			}

			if err := tx.Bucket(createdRunesBucket).Put(heightOutpointKey(height, created.Outpoint()), []byte{1}); err != nil {
				return fmt.Errorf("created rune index write error: %w", err)
			}
		}
	}

	if uint64(height) == update.Rune.ID.Block && state == nil { //nolint:gosec // heights are not negative
		return fmt.Errorf("%w: block %d has no transaction %d", indexer.ErrInvalidEtching, height, update.Rune.ID.Tx)
	}

	for _, utxo := range update.Created {
		utxo.Runes = amounts[utxo.Outpoint()]
	}

	if !changed {
		return nil
	}

	return put(tx.Bucket(runeStatesBucket), heightKey(height), state)
}

// spendRunes moves the outputs that the transaction spends to the history and returns their amounts.
func spendRunes(tx *bolt.Tx, t *indexer.Tx, height int64) (map[indexer.Outpoint]runes.Uint128, error) {
	live := tx.Bucket(runeOutpointsBucket)
	inputs := make(map[indexer.Outpoint]runes.Uint128)

	for _, in := range t.Inputs {
		op := indexer.Outpoint{TxID: in.TxID, Vout: in.Vout}
		key := outpointKey(op)

		data := live.Get(key)
		if data == nil {
			continue
		}

		var spent indexer.RuneOutpoint
		if err := json.Unmarshal(data, &spent); err != nil {
			return nil, fmt.Errorf("decode rune outpoint: %w", err)
		}

		inputs[op] = spent.Amount

		if err := put(tx.Bucket(spentRunesBucket), heightOutpointKey(height, op), &spent); err != nil {
			return nil, err
		}

		if err := live.Delete(key); err != nil {
			return nil, fmt.Errorf("delete rune outpoint: %w", err)
		}
	}

	return inputs, nil
}

// revertRunes undoes what the blocks above height did with the tracked rune.
func revertRunes(tx *bolt.Tx, height int64) error {
	live := tx.Bucket(runeOutpointsBucket)

	// spent ones first: one that was created above height too is deleted after that
	err := deleteAbove(tx.Bucket(spentRunesBucket), height, func(key, value []byte) error {
		return live.Put(key[heightKeySize:], value)
	})
	if err != nil {
		return err
	}

	err = deleteAbove(tx.Bucket(createdRunesBucket), height, func(key, _ []byte) error {
		return live.Delete(key[heightKeySize:])
	})
	if err != nil {
		return err
	}

	return deleteAbove(tx.Bucket(runeStatesBucket), height, func(_, _ []byte) error { return nil })
}

// deleteAbove deletes the rows of the blocks above height, after calling undo for each.
func deleteAbove(bucket *bolt.Bucket, height int64, undo func(key, value []byte) error) error {
	var keys [][]byte

	cursor := bucket.Cursor()
	for k, v := cursor.Seek(heightKey(height + 1)); k != nil; k, v = cursor.Next() {
		if err := undo(k, v); err != nil {
			return err
		}

		keys = append(keys, append([]byte(nil), k...))
	}

	for _, k := range keys {
		if err := bucket.Delete(k); err != nil {
			return err
		}
	}

	return nil
}
