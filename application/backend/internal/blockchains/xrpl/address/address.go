// Package address reads an XRPL classic address in its one canonical spelling.
package address

import (
	"errors"
	"fmt"
	"strings"

	addresscodec "github.com/XRPLF/xrpl-go/address-codec"
)

var ErrInvalid = errors.New("not an XRPL classic address")

// Checked here first: xrpl-go's decoder before 0.4.0 panicked on a character past U+00FF.
const alphabet = "rpshnaf39wBUDNEGHJKLM4PQRST7VWXYZ2bcdeCg65jkm8oFqi1tuvAxyz"

// No classic address is longer; the decoder before 0.4.0 took any length, at a cost that grows with its square.
const maxLength = 35

// AccountID decodes a classic address in its one canonical spelling; anything else is ErrInvalid.
func AccountID(value string) ([]byte, error) {
	if len(value) > maxLength {
		return nil, fmt.Errorf("%w: %d characters, more than any has", ErrInvalid, len(value))
	}
	for index := 0; index < len(value); index++ {
		if strings.IndexByte(alphabet, value[index]) < 0 {
			return nil, fmt.Errorf("%w: byte %d is outside its alphabet", ErrInvalid, index)
		}
	}
	_, accountID, err := addresscodec.DecodeClassicAddressToAccountID(value)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	canonical, err := addresscodec.EncodeAccountIDToClassicAddress(accountID)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if canonical != value {
		return nil, fmt.Errorf("%w: not its canonical spelling", ErrInvalid)
	}
	return accountID, nil
}
