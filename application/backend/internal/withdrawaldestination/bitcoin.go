package withdrawaldestination

import (
	"fmt"

	btcaddress "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"

	"fiatless/pkg/blockchains/kernel"
)

func validateBitcoin(input string, network kernel.BitcoinNetwork) (string, AddressType, error) {
	params := bitcoinParams(network)
	decoded, err := btcaddress.DecodeAddress(input, params)
	if err != nil {
		// Base58 addresses carry a version byte that DecodeAddress resolves
		// against the supplied network. Probe the one other supported network
		// only to distinguish a valid wrong-network address from malformed
		// input; the alternate result is never returned or accepted.
		alternate := alternateBitcoinParams(network)
		if other, otherErr := btcaddress.DecodeAddress(input, alternate); otherErr == nil && other.IsForNet(alternate) {
			return "", "", fmt.Errorf("%w: bitcoin %s", ErrWrongNetwork, network)
		}
		return "", "", fmt.Errorf("%w: bitcoin: %v", ErrInvalidAddress, err)
	}
	if !decoded.IsForNet(params) {
		return "", "", fmt.Errorf("%w: bitcoin %s", ErrWrongNetwork, network)
	}

	var kind AddressType
	switch decoded.(type) {
	case *btcaddress.AddressPubKeyHash:
		kind = AddressTypeBitcoinP2PKH
	case *btcaddress.AddressScriptHash:
		kind = AddressTypeBitcoinP2SH
	case *btcaddress.AddressWitnessPubKeyHash:
		kind = AddressTypeBitcoinBech32
	case *btcaddress.AddressTaproot:
		kind = AddressTypeBitcoinP2TR
	default:
		return "", "", fmt.Errorf("%w: bitcoin %T", ErrUnsupportedType, decoded)
	}

	return decoded.EncodeAddress(), kind, nil
}

func bitcoinParams(network kernel.BitcoinNetwork) *chaincfg.Params {
	if network == kernel.BitcoinSignet {
		return &chaincfg.SigNetParams
	}
	return &chaincfg.MainNetParams
}

func alternateBitcoinParams(network kernel.BitcoinNetwork) *chaincfg.Params {
	if network == kernel.BitcoinMainnet {
		return &chaincfg.SigNetParams
	}
	return &chaincfg.MainNetParams
}
