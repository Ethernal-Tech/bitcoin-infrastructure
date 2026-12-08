package wallet

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/common"
)

type bip341Vectors struct {
	ScriptPubKey []struct {
		Given struct {
			InternalPubkey string          `json:"internalPubkey"`
			ScriptTree     json.RawMessage `json:"scriptTree"`
		} `json:"given"`
		Intermediary struct {
			LeafHashes    []string `json:"leafHashes"`
			MerkleRoot    string   `json:"merkleRoot"`
			TweakedPubkey string   `json:"tweakedPubkey"`
		} `json:"intermediary"`
		Expected struct {
			ScriptPubKey           string   `json:"scriptPubKey"`
			Address                string   `json:"bip350Address"`
			ScriptPathControlBlock []string `json:"scriptPathControlBlocks"`
		} `json:"expected"`
	} `json:"scriptPubKey"`
	KeyPathSpending []struct {
		Given struct {
			RawUnsignedTx string `json:"rawUnsignedTx"`
			UTXOsSpent    []struct {
				ScriptPubKey string `json:"scriptPubKey"`
				AmountSats   int64  `json:"amountSats"`
			} `json:"utxosSpent"`
		} `json:"given"`
		InputSpending []struct {
			Given struct {
				TxinIndex int `json:"txinIndex"`
				HashType  int `json:"hashType"`
			} `json:"given"`
			Intermediary struct {
				SigHash string `json:"sigHash"`
			} `json:"intermediary"`
			Expected struct {
				Witness []string `json:"witness"`
			} `json:"expected"`
		} `json:"inputSpending"`
	} `json:"keyPathSpending"`
}

func loadBIP341(t *testing.T) *bip341Vectors {
	t.Helper()

	data, err := os.ReadFile("testdata/bip341-wallet-test-vectors.json")
	require.NoError(t, err)

	var v bip341Vectors

	require.NoError(t, json.Unmarshal(data, &v))

	return &v
}

// treeLeaf is a leaf of a BIP341 vector script tree with the merkle path to the root.
type treeLeaf struct {
	version byte
	script  []byte
	path    [][]byte // sibling hashes, from the leaf up
}

// buildTree turns a vector's scriptTree (a leaf object or a two-element array) into a tapscript
// node and appends the leaves it contains to leaves.
func buildTree(t *testing.T, raw json.RawMessage, leaves *[]*treeLeaf) (txscript.TapNode, []*treeLeaf) {
	t.Helper()

	var pair []json.RawMessage

	if json.Unmarshal(raw, &pair) == nil {
		require.Len(t, pair, 2)

		left, leftLeaves := buildTree(t, pair[0], leaves)
		right, rightLeaves := buildTree(t, pair[1], leaves)

		lh, rh := left.TapHash(), right.TapHash()

		for _, l := range leftLeaves {
			l.path = append(l.path, rh[:])
		}

		for _, l := range rightLeaves {
			l.path = append(l.path, lh[:])
		}

		return txscript.NewTapBranch(left, right), append(leftLeaves, rightLeaves...)
	}

	var leaf struct {
		Script      string `json:"script"`
		LeafVersion byte   `json:"leafVersion"`
	}

	require.NoError(t, json.Unmarshal(raw, &leaf))

	l := &treeLeaf{version: leaf.LeafVersion, script: mustHex(t, leaf.Script)}
	*leaves = append(*leaves, l)

	return txscript.NewTapLeaf(txscript.TapscriptLeafVersion(l.version), l.script), []*treeLeaf{l}
}

// TestBIP341ScriptPubKeyVectors checks leaf hashes, the output key, scriptPubKey, bech32m
// address and control blocks against the official BIP341 wallet vectors.
func TestBIP341ScriptPubKeyVectors(t *testing.T) {
	t.Parallel()

	vectors := loadBIP341(t)
	require.Len(t, vectors.ScriptPubKey, 7)

	for i, v := range vectors.ScriptPubKey {
		t.Run(string(rune('0'+i)), func(t *testing.T) {
			t.Parallel()

			internal, err := schnorr.ParsePubKey(mustHex(t, v.Given.InternalPubkey))
			require.NoError(t, err)

			var (
				all    []*treeLeaf
				root   txscript.TapNode
				leaves []*treeLeaf
			)

			if string(v.Given.ScriptTree) == "null" {
				// key-path only: no script tree and no merkle root
				outKey := txscript.ComputeTaprootKeyNoScript(internal)
				key := XOnlyPubKey(schnorr.SerializePubKey(outKey))

				require.Equal(t, v.Expected.ScriptPubKey, hexOf(P2TRPkScript(key)))
				requireAddress(t, v.Expected.Address, key)

				return
			}

			root, leaves = buildTree(t, v.Given.ScriptTree, &all)
			require.Len(t, leaves, len(v.Intermediary.LeafHashes))

			for j, l := range all {
				h := tapLeafHash(l.version, l.script)
				require.Equal(t, v.Intermediary.LeafHashes[j], hexOf(h[:]))
			}

			rootHash := root.TapHash()
			require.Equal(t, v.Intermediary.MerkleRoot, hexOf(rootHash[:]))

			outKey := txscript.ComputeTaprootOutputKey(internal, rootHash[:])
			key := XOnlyPubKey(schnorr.SerializePubKey(outKey))

			require.Equal(t, v.Intermediary.TweakedPubkey, key.String())
			require.Equal(t, v.Expected.ScriptPubKey, hexOf(P2TRPkScript(key)))
			requireAddress(t, v.Expected.Address, key)

			for j, l := range all {
				first := l.version
				if outKey.Y().Bit(0) == 1 { // odd output key parity
					first |= 1
				}

				cb := append([]byte{first}, schnorr.SerializePubKey(internal)...)
				for _, sibling := range l.path {
					cb = append(cb, sibling...)
				}

				require.Equal(t, v.Expected.ScriptPathControlBlock[j], hexOf(cb))
			}
		})
	}
}

func requireAddress(t *testing.T, want string, key XOnlyPubKey) {
	t.Helper()

	got, err := P2TRAddress(key, common.NetworkMainnet)
	require.NoError(t, err)
	require.Equal(t, want, got)

	pkScript, err := PkScriptFromAddress(want, common.NetworkMainnet)
	require.NoError(t, err)
	require.Equal(t, P2TRPkScript(key), pkScript)
}

// TestBIP341KeyPathSighashVectors checks the signature hash of every input of the official
// vectors for every hash type, and that the vector's signatures verify against that hash.
//
// The official vectors contain no script-path sighash case, and the wallet only computes
// script-path digests, so this test checks btcd's key-path digest (through keyPathSigHash)
// against the vectors, not the wallet's own sighash code. The script-path digest is checked
// independently by TestSignTapscriptRunsInScriptEngine (btcd's tapscript interpreter) and by
// the regtest spend in TestIntegrationSpendMultiATaprootScript (Bitcoin Core).
func TestBIP341KeyPathSighashVectors(t *testing.T) {
	t.Parallel()

	vectors := loadBIP341(t)
	require.Len(t, vectors.KeyPathSpending, 1)

	v := vectors.KeyPathSpending[0]

	var tx wire.MsgTx

	require.NoError(t, tx.Deserialize(bytes.NewReader(mustHex(t, v.Given.RawUnsignedTx))))

	prevouts := make([]*wire.TxOut, len(v.Given.UTXOsSpent))
	for i, u := range v.Given.UTXOsSpent {
		prevouts[i] = wire.NewTxOut(u.AmountSats, mustHex(t, u.ScriptPubKey))
	}

	require.Len(t, v.InputSpending, 7)

	for _, in := range v.InputSpending {
		got, err := keyPathSigHash(&tx, prevouts, in.Given.TxinIndex, txscript.SigHashType(in.Given.HashType))
		require.NoError(t, err)
		require.Equal(t, in.Intermediary.SigHash, hexOf(got[:]), "input %d", in.Given.TxinIndex)

		// the witness signature is made by the tweaked key, which is the output key
		outKey, err := ParseXOnlyPubKey(prevouts[in.Given.TxinIndex].PkScript[2:])
		require.NoError(t, err)

		sig := mustHex(t, in.Expected.Witness[0])
		require.NoError(t, verifyHash(outKey, got, sig[:SignatureSize]))
	}
}
