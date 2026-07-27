package withdrawaldestination

import (
	"fmt"

	btcbase58 "github.com/btcsuite/btcd/address/v2/base58"
	"github.com/mr-tron/base58"
)

const tronAccountVersion byte = 0x41

func validateTron(input string) (string, error) {
	payload, version, err := btcbase58.CheckDecode(input)
	if err != nil {
		return "", fmt.Errorf("%w: TRON Base58Check: %v", ErrInvalidAddress, err)
	}
	if version != tronAccountVersion {
		return "", fmt.Errorf("%w: TRON version byte 0x%02x", ErrWrongNetwork, version)
	}
	if len(payload) != 20 {
		return "", fmt.Errorf("%w: TRON payload has %d bytes, expected 20", ErrInvalidAddress, len(payload))
	}
	if allZero(payload) {
		return "", fmt.Errorf("%w: zero TRON account", ErrUnsafeDestination)
	}
	canonical := btcbase58.CheckEncode(payload, tronAccountVersion)
	if canonical != input {
		return "", fmt.Errorf("%w: non-canonical TRON Base58Check encoding", ErrInvalidAddress)
	}
	return canonical, nil
}

func validateSolana(input string) (string, error) {
	decoded, err := base58.Decode(input)
	if err != nil {
		return "", fmt.Errorf("%w: Solana base58: %v", ErrInvalidAddress, err)
	}
	if len(decoded) != 32 {
		return "", fmt.Errorf("%w: Solana public key has %d bytes, expected 32", ErrInvalidAddress, len(decoded))
	}
	if allZero(decoded) {
		return "", fmt.Errorf("%w: Solana System Program", ErrUnsafeDestination)
	}
	canonical := base58.Encode(decoded)
	if canonical != input {
		return "", fmt.Errorf("%w: non-canonical Solana base58 encoding", ErrInvalidAddress)
	}
	return canonical, nil
}
