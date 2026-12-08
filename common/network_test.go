package common

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseNetwork(t *testing.T) {
	t.Parallel()

	cases := []struct {
		input string
		want  Network
	}{
		{"mainnet", NetworkMainnet},
		{"main", NetworkMainnet},
		{"MainNet", NetworkMainnet},
		{"testnet4", NetworkTestnet4},
		{"test4", NetworkTestnet4},
		{"testnet4\t", NetworkTestnet4},
		{"signet", NetworkSignet},
		{" signet\n", NetworkSignet},
		{"regtest", NetworkRegtest},
		{"REGTEST", NetworkRegtest},
	}

	for _, tc := range cases {
		got, err := ParseNetwork(tc.input)
		require.NoError(t, err, tc.input)
		assert.Equal(t, tc.want, got, tc.input)
	}

	for _, input := range []string{"", "testnet", "testnet3", "test", "simnet", "bitcoin"} {
		_, err := ParseNetwork(input)
		require.ErrorContains(t, err, "unsupported bitcoin network", input)
	}
}

func TestNetworkParams(t *testing.T) {
	t.Parallel()

	cases := []struct {
		network     Network
		name        string
		bech32HRP   string
		defaultPort string
	}{
		{NetworkMainnet, "mainnet", "bc", "8333"},
		{NetworkTestnet4, "testnet4", "tb", "48333"},
		{NetworkSignet, "signet", "tb", "38333"},
		{NetworkRegtest, "regtest", "bcrt", "18444"},
	}

	require.Len(t, cases, len(SupportedNetworks()), "every supported network has a case")

	for _, tc := range cases {
		params, err := tc.network.Params()
		require.NoError(t, err)
		assert.Equal(t, tc.name, params.Name)
		assert.Equal(t, tc.bech32HRP, params.Bech32HRPSegwit)
		assert.Equal(t, tc.defaultPort, params.DefaultPort)
		assert.Equal(t, tc.network != NetworkMainnet, tc.network.IsTest())
	}

	_, err := Network("testnet3").Params()
	require.ErrorContains(t, err, "unsupported bitcoin network")
}

func TestNetworkRoundTrip(t *testing.T) {
	t.Parallel()

	for _, network := range SupportedNetworks() {
		params, err := network.Params()
		require.NoError(t, err)

		parsed, err := ParseNetwork(params.Name)
		require.NoError(t, err)
		assert.Equal(t, network, parsed)
		assert.Equal(t, params.Name, network.String())
	}
}
