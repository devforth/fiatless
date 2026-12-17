package address

import (
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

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

	const shape, checksum = "invalid Ethereum address", "invalid Ethereum address checksum"
	bad := map[string]string{
		"hello":                        shape,
		"0x123":                        shape,
		"0x" + strings.Repeat("a", 39): shape,
		"0x" + strings.Repeat("a", 41): shape,
		"0xZZ58effd232b4033e47d90003d41ec34ecaeda94": shape,
		"":                         shape,
		flipFirstLetter(canonical): checksum, // mixed-case with a broken EIP-55 checksum
	}
	for s, want := range bad {
		if _, err := NewEthereumAddressFromString(s); err == nil || err.Error() != want {
			t.Errorf("%q answered %v, want %q", s, err, want)
		}
	}
}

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
