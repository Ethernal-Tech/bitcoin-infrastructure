package common

import (
	"fmt"
	"strings"

	"github.com/btcsuite/btcd/chaincfg/v2"
)

// Network names a Bitcoin network the bridge can run on. The values match the network names
// Bitcoin Core uses (`getblockchaininfo` returns them as "chain", except "main" and "test4").
type Network string

const (
	NetworkMainnet  Network = "mainnet"
	NetworkTestnet4 Network = "testnet4"
	NetworkSignet   Network = "signet"
	NetworkRegtest  Network = "regtest"
)

// SupportedNetworks lists every network ParseNetwork accepts.
func SupportedNetworks() []Network {
	return []Network{NetworkMainnet, NetworkTestnet4, NetworkSignet, NetworkRegtest}
}

// ParseNetwork converts a configured network name to a Network. It is case-insensitive and also
// accepts the chain names bitcoind reports in `getblockchaininfo` ("main", "test4").
// Testnet3 is not supported: it is deprecated in favour of testnet4.
func ParseNetwork(name string) (Network, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "mainnet", "main":
		return NetworkMainnet, nil
	case "testnet4", "test4":
		return NetworkTestnet4, nil
	case "signet":
		return NetworkSignet, nil
	case "regtest":
		return NetworkRegtest, nil
	default:
		return "", fmt.Errorf("unsupported bitcoin network %q", name)
	}
}

// Params returns the btcd chain parameters of the network: address prefixes, the bech32 HRP,
// genesis block, default ports and consensus constants. Signet means the default public signet;
// a custom signet (its own challenge script) needs chaincfg.CustomSignetParams instead.
func (n Network) Params() (*chaincfg.Params, error) {
	switch n {
	case NetworkMainnet:
		return &chaincfg.MainNetParams, nil
	case NetworkTestnet4:
		return &chaincfg.TestNet4Params, nil
	case NetworkSignet:
		return &chaincfg.SigNetParams, nil
	case NetworkRegtest:
		return &chaincfg.RegressionNetParams, nil
	default:
		return nil, fmt.Errorf("unsupported bitcoin network %q", string(n))
	}
}

// IsTest reports whether coins on the network have no value (every network except mainnet).
func (n Network) IsTest() bool {
	return n != NetworkMainnet
}

func (n Network) String() string {
	return string(n)
}
