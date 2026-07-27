package withdrawaldestination

import (
	"fmt"

	addresscodec "github.com/Peersyst/xrpl-go/address-codec"
)

func validateXRPL(input string) (string, error) {
	_, accountID, err := addresscodec.DecodeClassicAddressToAccountID(input)
	if err != nil {
		return "", fmt.Errorf("%w: XRPL classic address: %v", ErrInvalidAddress, err)
	}
	if allZero(accountID) {
		return "", fmt.Errorf("%w: XRPL ACCOUNT_ZERO", ErrUnsafeDestination)
	}
	canonical, err := addresscodec.EncodeAccountIDToClassicAddress(accountID)
	if err != nil {
		return "", fmt.Errorf("%w: XRPL classic address: %v", ErrInvalidAddress, err)
	}
	if canonical != input {
		return "", fmt.Errorf("%w: non-canonical XRPL classic address", ErrInvalidAddress)
	}
	return canonical, nil
}
