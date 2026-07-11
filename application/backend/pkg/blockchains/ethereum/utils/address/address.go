package address

import (
	"crypto/ecdsa"
	"errors"
	"fmt"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/tyler-smith/go-bip32"
)

type EthereumAddress = common.Address

func NewEthereumAddressFromPrivateKey(privateKey *ecdsa.PrivateKey) (*EthereumAddress, error) {
	publicKey := privateKey.Public()
	publicKeyECDSA, ok := publicKey.(*ecdsa.PublicKey)
	if !ok {
		return nil, errors.New("error casting public key to ECDSA")
	}

	address := crypto.PubkeyToAddress(*publicKeyECDSA)
	return &address, nil
}

func NewEthereumAddressFromBip32Key(bip32Key *bip32.Key) (*EthereumAddress, error) {
	privateKey, err := crypto.ToECDSA(bip32Key.Key)
	if err != nil {
		return nil, fmt.Errorf("failed to convert bip32 key to ECDSA: %w", err)
	}

	return NewEthereumAddressFromPrivateKey(privateKey)
}

func NewEthereumAddressFromString(addressString string) (*EthereumAddress, error) {
	// common.HexToAddress never errors — it strips non-hex and left-pads/truncates
	// to 20 bytes, so garbage like "hello" or a truncated address would silently
	// resolve to a valid-looking (wrong, unrecoverable) address. IsHexAddress
	// enforces the 0x + 40-hex-char shape.
	if !common.IsHexAddress(addressString) {
		return nil, errors.New("invalid Ethereum address")
	}
	address := common.HexToAddress(addressString)

	// A mixed-case input is an EIP-55 checksummed address: verify the checksum so a
	// typo (which perturbs the case pattern) is rejected rather than resolving to a
	// different address. All-lower / all-upper inputs are not checksummed.
	body := strings.TrimPrefix(strings.TrimPrefix(addressString, "0x"), "0X")
	if strings.ToLower(body) != body && strings.ToUpper(body) != body && address.Hex() != "0x"+body {
		return nil, errors.New("invalid Ethereum address checksum")
	}

	return &address, nil
}
