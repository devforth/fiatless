package withdrawaldestination

import (
	"fmt"

	"github.com/ethereum/go-ethereum/common"
)

func validateEVM(input string) (string, error) {
	if len(input) != 42 || input[:2] != "0x" || !common.IsHexAddress(input) {
		return "", fmt.Errorf("%w: EVM addresses require 0x followed by exactly 40 hexadecimal characters", ErrInvalidAddress)
	}

	address := common.HexToAddress(input)
	if address == (common.Address{}) {
		return "", fmt.Errorf("%w: zero EVM address", ErrUnsafeDestination)
	}
	canonical := address.Hex()
	if evmBurnAddresses[canonical] {
		return "", fmt.Errorf("%w: EVM burn address", ErrUnsafeDestination)
	}
	if input != canonical {
		return "", fmt.Errorf("%w: %w: expected EIP-55 address %s", ErrInvalidAddress, ErrInvalidChecksum, canonical)
	}
	return canonical, nil
}
