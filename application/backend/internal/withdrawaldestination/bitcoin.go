package withdrawaldestination

import (
	"fmt"

	btcaddress "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/txscript/v2"

	"github.com/devforth/fiatless/application/backend/pkg/blockchains/kernel"
)

func validateBitcoin(input string, network kernel.BitcoinNetwork) (string, AddressType, []byte, error) {
	params := bitcoinParams(network)
	decoded, err := btcaddress.DecodeAddress(input, params)
	if err != nil {
		// Probe the other network only to report a wrong-network address; never accept it.
		alternate := alternateBitcoinParams(network)
		if other, otherErr := btcaddress.DecodeAddress(input, alternate); otherErr == nil && other.IsForNet(alternate) {
			return "", "", nil, fmt.Errorf("%w: bitcoin %s", ErrWrongNetwork, network)
		}
		return "", "", nil, fmt.Errorf("%w: bitcoin: %v", ErrInvalidAddress, err)
	}
	if !decoded.IsForNet(params) {
		return "", "", nil, fmt.Errorf("%w: bitcoin %s", ErrWrongNetwork, network)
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
		return "", "", nil, fmt.Errorf("%w: bitcoin %T", ErrUnsupportedType, decoded)
	}
	if allZero(decoded.ScriptAddress()) || bitcoinBurnAddresses[decoded.EncodeAddress()] {
		return "", "", nil, fmt.Errorf("%w: bitcoin burn address", ErrUnsafeDestination)
	}
	script, err := txscript.PayToAddrScript(decoded)
	if err != nil {
		return "", "", nil, fmt.Errorf("%w: bitcoin: %v", ErrInvalidAddress, err)
	}
	return decoded.EncodeAddress(), kind, script, nil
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
