package withdrawaldestination

import (
	"errors"
	"fmt"

	btcaddress "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/address/v2/bech32"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/txscript/v2"

	"github.com/devforth/fiatless/application/backend/pkg/blockchains/kernel"
)

func validateBitcoin(input string, network kernel.BitcoinNetwork) (string, AddressType, []byte, error) {
	params := bitcoinParams(network)
	decoded, err := btcaddress.DecodeAddress(input, params)
	var unreadVersion btcaddress.UnsupportedWitnessVerError
	var unreadSize btcaddress.UnsupportedWitnessProgLenError
	wellFormed := err == nil || errors.As(err, &unreadVersion) || errors.As(err, &unreadSize)
	// Only v0 and v1's 32-byte taproot key pay anyone today; btcd reads a v1 program of 20 bytes as v0's P2WPKH.
	if version, size, ok := witnessProgram(input); wellFormed && ok && version != 0 && (version != 1 || size != 32) {
		return "", "", nil, fmt.Errorf("%w: bitcoin witness version %d program of %d bytes", ErrUnsupportedType,
			version, size)
	}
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
	case *btcaddress.AddressWitnessScriptHash:
		kind = AddressTypeBitcoinP2WSH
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

// A segwit address's witness version and program size, as BIP-350 reads it.
func witnessProgram(input string) (byte, int, bool) {
	_, data, _, err := bech32.DecodeGeneric(input)
	if err != nil || len(data) == 0 {
		return 0, 0, false
	}
	program, err := bech32.ConvertBits(data[1:], 5, 8, false)
	return data[0], len(program), err == nil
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
