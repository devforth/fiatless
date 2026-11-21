// Package address reads an XRPL classic address without handing xrpl-go a string its decoder panics on.
package address

import (
	"errors"
	"fmt"
	"strings"

	addresscodec "github.com/Peersyst/xrpl-go/address-codec"
)

var ErrInvalid = errors.New("not an XRPL classic address")

// xrpl-go's decoder indexes a 256-entry table by rune, so a character past U+00FF panics it.
const alphabet = "rpshnaf39wBUDNEGHJKLM4PQRST7VWXYZ2bcdeCg65jkm8oFqi1tuvAxyz"

// No classic address is longer; the decoder's cost grows with the square of the length.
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
