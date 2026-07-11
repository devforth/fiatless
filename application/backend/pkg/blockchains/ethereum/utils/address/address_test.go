package address

import (
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

// TestNewEthereumAddressFromStringValidation verifies the H-2 fix: garbage and
// bad-checksum input is rejected instead of silently resolving to a wrong,
// unrecoverable address.
func TestNewEthereumAddressFromStringValidation(t *testing.T) {
	canonical := common.HexToAddress("0x9858effd232b4033e47d90003d41ec34ecaeda94").Hex() // EIP-55 checksummed

	good := []string{
		canonical,
		strings.ToLower(canonical), // all-lower, not checksummed
		"0x" + strings.ToUpper(strings.TrimPrefix(canonical, "0x")), // all-upper, not checksummed
	}
	for _, s := range good {
		if _, err := NewEthereumAddressFromString(s); err != nil {
			t.Errorf("expected %q to be valid, got error: %v", s, err)
		}
	}

	bad := []string{
		"hello",
		"0x123",
		"0x" + strings.Repeat("a", 39), // 39 hex chars (too short)
		"0x" + strings.Repeat("a", 41), // 41 hex chars (too long)
		"0xZZ58effd232b4033e47d90003d41ec34ecaeda94", // non-hex
		"",
		flipFirstLetter(canonical), // mixed-case with a broken EIP-55 checksum
	}
	for _, s := range bad {
		if _, err := NewEthereumAddressFromString(s); err == nil {
			t.Errorf("expected %q to be rejected, but it was accepted", s)
		}
	}
}

// flipFirstLetter flips the case of the first a-f/A-F char (after 0x), producing
// a mixed-case string that is no longer the canonical EIP-55 form.
func flipFirstLetter(addr string) string {
	b := []byte(addr)
	for i := 2; i < len(b); i++ {
		switch {
		case b[i] >= 'a' && b[i] <= 'f':
			b[i] -= 32
			return string(b)
		case b[i] >= 'A' && b[i] <= 'F':
			b[i] += 32
			return string(b)
		}
	}
	return addr
}
