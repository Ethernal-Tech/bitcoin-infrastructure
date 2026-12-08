package wallet

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/common"
)

func TestThreshold(t *testing.T) {
	t.Parallel()

	for n, want := range map[int]int{1: 1, 2: 2, 3: 3, 4: 3, 5: 4, 6: 5, 7: 5, 10: 7, 20: 14} {
		require.Equal(t, want, Threshold(n), "n=%d", n)
	}
}

func TestNUMSPointIsValid(t *testing.T) {
	t.Parallel()

	_, err := numsPoint()
	require.NoError(t, err)
}

// goldenAddresses were produced by the prototype implementation for keys testKey(0..n-1) with
// k = Threshold(n); the library must derive the same addresses.
var goldenAddresses = []struct {
	n, k    int
	mainnet string
	regtest string
	control string
}{
	{4, 3, "bc1pzt95kyzdaq5asjwesl9vc4zw7zascfeftrcwke7xw6kwc88fvucssz88tm", "bcrt1pzt95kyzdaq5asjwesl9vc4zw7zascfeftrcwke7xw6kwc88fvucs2nmwyw", "c150929b74c1a04954b78b4b6035e97a5e078a5a0f28ec96d547bfee9ace803ac0"},
	{7, 5, "bc1pr8a340zq9jnd6aajymrfgxwfv4t3rpkc5322faz3gjera4ds08uqgmwxaq", "bcrt1pr8a340zq9jnd6aajymrfgxwfv4t3rpkc5322faz3gjera4ds08uqj2j0j4", "c050929b74c1a04954b78b4b6035e97a5e078a5a0f28ec96d547bfee9ace803ac0"},
	{10, 7, "bc1plpru3yh6nxtq5kqx79f0pquewsr7e55k87s9mvk7d9ufnp93jmtqwjeu7p", "bcrt1plpru3yh6nxtq5kqx79f0pquewsr7e55k87s9mvk7d9ufnp93jmtq5r9435", "c150929b74c1a04954b78b4b6035e97a5e078a5a0f28ec96d547bfee9ace803ac0"},
	{20, 14, "bc1p7glewyhgftp86prv7pgfefkgntw5vzakzwhz2rs8mfcgdtcsguxsnpq72s", "bcrt1p7glewyhgftp86prv7pgfefkgntw5vzakzwhz2rs8mfcgdtcsguxsfsuh99", "c050929b74c1a04954b78b4b6035e97a5e078a5a0f28ec96d547bfee9ace803ac0"},
}

func TestMultiATaprootScriptMatchesPrototype(t *testing.T) {
	t.Parallel()

	for _, g := range goldenAddresses {
		keys := pubKeys(testKeys(t, g.n))
		require.Equal(t, g.k, Threshold(g.n))

		script, err := NewMultiATaprootScript(keys, g.k)
		require.NoError(t, err)

		mainnet, err := script.Address(common.NetworkMainnet)
		require.NoError(t, err)
		require.Equal(t, g.mainnet, mainnet, "n=%d", g.n)

		regtest, err := script.Address(common.NetworkRegtest)
		require.NoError(t, err)
		require.Equal(t, g.regtest, regtest, "n=%d", g.n)

		require.Equal(t, g.control, hexOf(script.ControlBlock()), "n=%d", g.n)

		// the key order given must not matter
		reversed := make([]XOnlyPubKey, len(keys))
		for i, k := range keys {
			reversed[len(keys)-1-i] = k
		}

		other, err := NewMultiATaprootScript(reversed, g.k)
		require.NoError(t, err)
		require.Equal(t, script.PkScript(), other.PkScript())
	}
}

func TestMultiATaprootScriptShape(t *testing.T) {
	t.Parallel()

	script, err := NewMultiATaprootScript(pubKeys(testKeys(t, 3)), 3)
	require.NoError(t, err)

	keys := script.Keys()
	require.True(t, keys[0].String() < keys[1].String() && keys[1].String() < keys[2].String())

	// <k1> CHECKSIG <k2> CHECKSIGADD <k3> CHECKSIGADD OP_3 NUMEQUAL
	want := "20" + keys[0].String() + "ac" + "20" + keys[1].String() + "ba" + "20" + keys[2].String() + "ba" + "53" + "9c"
	require.Equal(t, want, hexOf(script.Leaf()))

	require.Equal(t, "tr(50929b74c1a04954b78b4b6035e97a5e078a5a0f28ec96d547bfee9ace803ac0,multi_a(3,"+
		strings.Join([]string{keys[0].String(), keys[1].String(), keys[2].String()}, ",")+"))", script.Descriptor())

	leafHash := TapLeafHash(LeafVersionTapscript, script.Leaf())
	require.Equal(t, leafHash, script.LeafHash())
	require.Equal(t, byte(0xc0), LeafVersionTapscript)

	// the pkScript is OP_1 <32-byte key>
	require.Len(t, script.PkScript(), 34)
	require.Equal(t, []byte{0x51, 0x20}, script.PkScript()[:2])
	require.Equal(t, 0, script.KeyIndex(keys[0]))
	require.Equal(t, -1, script.KeyIndex(XOnlyPubKey{}))
}

func TestMultiATaprootScriptRejectsBadInput(t *testing.T) {
	t.Parallel()

	keys := pubKeys(testKeys(t, 21))

	_, err := NewMultiATaprootScript(keys[:20], 14)
	require.NoError(t, err)

	cases := map[string]struct {
		keys []XOnlyPubKey
		k    int
	}{
		"empty":         {nil, 1},
		"too many keys": {keys, 15},
		"k zero":        {keys[:4], 0},
		"k above n":     {keys[:4], 5},
		"k negative":    {keys[:4], -1},
		"duplicate":     {[]XOnlyPubKey{keys[0], keys[1], keys[0]}, 2},
		"not on curve":  {[]XOnlyPubKey{keys[0], {0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}}, 1},
	}

	for name, c := range cases {
		_, err := NewMultiATaprootScript(c.keys, c.k)
		require.Error(t, err, name)
	}
}

func TestAddressNetworks(t *testing.T) {
	t.Parallel()

	script, err := NewMultiATaprootScript(pubKeys(testKeys(t, 4)), 3)
	require.NoError(t, err)

	prefixes := map[common.Network]string{
		common.NetworkMainnet:  "bc1p",
		common.NetworkTestnet4: "tb1p",
		common.NetworkSignet:   "tb1p",
		common.NetworkRegtest:  "bcrt1p",
	}

	for network, prefix := range prefixes {
		addr, err := script.Address(network)
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(addr, prefix), "%s: %s", network, addr)

		pkScript, err := PkScriptFromAddress(addr, network)
		require.NoError(t, err)
		require.Equal(t, script.PkScript(), pkScript)
	}

	mainnet, err := script.Address(common.NetworkMainnet)
	require.NoError(t, err)

	_, err = PkScriptFromAddress(mainnet, common.NetworkRegtest)
	require.Error(t, err)

	_, err = script.Address(common.Network("bogus"))
	require.Error(t, err)
}

func TestWitness(t *testing.T) {
	t.Parallel()

	script, err := NewMultiATaprootScript(pubKeys(testKeys(t, 4)), 3)
	require.NoError(t, err)

	sig := make([]byte, SignatureSize)

	stack, err := script.Witness(map[int][]byte{0: sig, 1: sig, 3: sig})
	require.NoError(t, err)
	require.Len(t, stack, 6)
	require.Equal(t, sig, stack[0]) // key 3 first, key 0 last before the script
	require.Empty(t, stack[1])      // key 2 did not sign
	require.Equal(t, sig, stack[3])
	require.Equal(t, script.Leaf(), stack[4])
	require.Equal(t, script.ControlBlock(), stack[5])

	for _, bad := range []map[int][]byte{
		{0: sig, 1: sig},
		{0: sig, 1: sig, 2: sig, 3: sig},
		{0: sig, 1: sig, 4: sig},
		{0: sig, 1: sig, 2: sig[:63]},
	} {
		_, err := script.Witness(bad)
		require.Error(t, err)
	}
}
