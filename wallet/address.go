package wallet

import (
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/txscript/v2"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/common"
)

// P2TRPkScript returns the scriptPubKey OP_1 <output key> of a Taproot output.
func P2TRPkScript(outputKey XOnlyPubKey) []byte {
	return append([]byte{txscript.OP_1, txscript.OP_DATA_32}, outputKey[:]...)
}

// P2TRAddress encodes a Taproot output key as a bech32m address of the network.
func P2TRAddress(outputKey XOnlyPubKey, network common.Network) (string, error) {
	params, err := network.Params()
	if err != nil {
		return "", err
	}

	addr, err := address.NewAddressTaproot(outputKey[:], params)
	if err != nil {
		return "", fmt.Errorf("encode taproot address: %w", err)
	}

	return addr.EncodeAddress(), nil
}

// Address returns the bech32m P2TR address of the script on the network.
func (s *MultiATaprootScript) Address(network common.Network) (string, error) {
	return P2TRAddress(s.outputKey, network)
}

// PkScriptFromAddress decodes an address of the network and returns its scriptPubKey. It
// accepts any address type Bitcoin Core does and rejects one of another network.
func PkScriptFromAddress(addr string, network common.Network) ([]byte, error) {
	params, err := network.Params()
	if err != nil {
		return nil, err
	}

	decoded, err := address.DecodeAddress(addr, params)
	if err != nil {
		return nil, fmt.Errorf("decode address %q: %w", addr, err)
	}

	if !decoded.IsForNet(params) {
		return nil, errors.New("address is for another network")
	}

	script, err := txscript.PayToAddrScript(decoded)
	if err != nil {
		return nil, fmt.Errorf("script of address %q: %w", addr, err)
	}

	return script, nil
}
