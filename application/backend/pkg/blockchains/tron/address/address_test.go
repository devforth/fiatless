package address

import (
	"errors"
	"testing"

	"github.com/btcsuite/btcd/address/v2/base58"
)

// TestBase58CheckVectors pins the wire spelling of a Tron address with vectors
// produced by the implementation in use when the test was written. A Tron
// address is Base58CHECK: version 0x41, the 20-byte account, a 4-byte
// double-SHA256 checksum. The raw/checked distinction is the trap: a raw
// decoder would accept both rejected inputs below.
func TestBase58CheckVectors(t *testing.T) {
	for _, v := range []struct{ name, hex, base58 string }{
		{"USDT contract",
			"41a614f803b6fd780986a42c78ec9c7f77e6ded13c",
			"TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"},
		{"all-zero account",
			"410000000000000000000000000000000000000000",
			"T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb"},
	} {
		t.Run(v.name, func(t *testing.T) {
			parsed, err := NewTronAddressFromBase58(v.base58)
			if err != nil {
				t.Fatalf("decode %q: %v", v.base58, err)
			}
			if parsed.Hex() != v.hex {
				t.Fatalf("decoded to %s, want %s", parsed.Hex(), v.hex)
			}
			if parsed.String() != v.base58 {
				t.Fatalf("re-encoded to %q, want %q", parsed.String(), v.base58)
			}
			// String() hand-rolls the checksum; it must agree with the library's.
			if want := base58.CheckEncode(parsed.Bytes()[1:], 0x41); parsed.String() != want {
				t.Fatalf("String() = %q, CheckEncode = %q", parsed.String(), want)
			}
		})
	}

	if parsed, err := NewTronAddressFromBase58(""); err == nil {
		t.Fatalf("an empty address was accepted as %s", parsed.Hex())
	}
	for _, v := range []struct{ name, input string }{
		{"last character corrupted", "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6u"},
		{"raw base58 of the 21 bytes, no checksum", "4zqZNahPnCmok3WJ7K7K12PRgafvb"},
	} {
		t.Run(v.name, func(t *testing.T) {
			if _, err := NewTronAddressFromBase58(v.input); !errors.Is(err, base58.ErrChecksum) {
				t.Fatalf("error = %v, want ErrChecksum", err)
			}
		})
	}
}
