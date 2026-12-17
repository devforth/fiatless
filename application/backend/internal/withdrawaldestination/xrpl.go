package withdrawaldestination

import (
	"fmt"

	xrpladdress "github.com/devforth/fiatless/application/backend/internal/blockchains/xrpl/address"
)

func validateXRPL(input string) (string, error) {
	accountID, err := xrpladdress.AccountID(input)
	if err != nil {
		return "", fmt.Errorf("%w: XRPL classic address: %v", ErrInvalidAddress, err)
	}
	if allZero(accountID) {
		return "", fmt.Errorf("%w: XRPL ACCOUNT_ZERO", ErrUnsafeDestination)
	}
	if xrplBurnAddresses[input] {
		return "", fmt.Errorf("%w: XRPL black hole account", ErrUnsafeDestination)
	}
	return input, nil
}
