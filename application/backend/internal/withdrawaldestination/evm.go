package withdrawaldestination

import (
	"fmt"
	"strings"

	"github.com/ethereum/go-ethereum/common"
)

func validateEVM(input string, policy EVMChecksumPolicy) (string, error) {
	if len(input) != 42 || input[:2] != "0x" || !common.IsHexAddress(input) {
		return "", fmt.Errorf("%w: EVM addresses require 0x followed by exactly 40 hexadecimal characters", ErrInvalidAddress)
	}

	address := common.HexToAddress(input)
	if address == (common.Address{}) {
		return "", fmt.Errorf("%w: zero EVM address", ErrUnsafeDestination)
	}
	canonical := address.Hex()
	switch policy {
	case EVMChecksumRequired:
		if input != canonical {
			return "", fmt.Errorf("%w: %w: expected EIP-55 address %s", ErrInvalidAddress, ErrInvalidChecksum, canonical)
		}
	case EVMChecksumWhenMixed:
		body := input[2:]
		unchecksummed := body == strings.ToLower(body) || body == strings.ToUpper(body)
		if !unchecksummed && input != canonical {
			return "", fmt.Errorf("%w: %w: invalid mixed-case EIP-55 address", ErrInvalidAddress, ErrInvalidChecksum)
		}
	default:
		panic("EVM checksum policy was not validated")
	}
	return canonical, nil
}
