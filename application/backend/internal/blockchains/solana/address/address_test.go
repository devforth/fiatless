package address

import "testing"

// A Solana key is raw base58 of 32 bytes: no version byte, no checksum, leading zeros as '1'.
func TestBase58Vectors(t *testing.T) {
	for _, v := range []struct{ name, hex, base58 string }{
		{"System Program, all zero bytes",
			"0000000000000000000000000000000000000000000000000000000000000000",
			"11111111111111111111111111111111"},
		{"ascending bytes",
			"0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20",
			"4wBqpZM9xaSheZzJSMawUKKwhdpChKbZ5eu5ky4Vigw"},
		{"all 0xff",
			"ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff",
			"JEKNVnkbo3jma5nREBBJCDoXFVeKkD56V3xKrvRmWxFG"},
		{"two leading zero bytes",
			"00000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e",
			"11CiMQsCUhqABwwLyCFeX2iPnBZX3s28dUUCBrirhs"},
		{"mixed-case spread",
			"00090e171c252a333841464f545d626b70797e878c959aa3a8b1b6bfc4cdd2db",
			"191Uzzf6gvqzME2RP2t94D68tummngWPnP5MWGsHyHU"},
	} {
		t.Run(v.name, func(t *testing.T) {
			parsed, err := NewSolanaAddressFromBase58(v.base58)
			if err != nil {
				t.Fatalf("decode %q: %v", v.base58, err)
			}
			if parsed.Hex() != v.hex {
				t.Fatalf("decoded to %s, want %s", parsed.Hex(), v.hex)
			}
			if parsed.String() != v.base58 {
				t.Fatalf("re-encoded to %q, want %q", parsed.String(), v.base58)
			}
		})
	}

	for _, v := range []struct{ name, input, refusal string }{
		{"empty", "", "empty address"},
		{"characters outside the alphabet", "0OIl", "invalid base58 address"},
		{"31 bytes", "thX6LZfHDZZKUs92febYZhYRcXddmzfzF2NvTkPNE", "invalid address length: got 31, want 32"},
		{"33 bytes", "JNArUumxYJcSQpbuxuroRZtcSMVLcy5WbYGt14SRm1Fv", "invalid address length: got 33, want 32"},
	} {
		t.Run(v.name, func(t *testing.T) {
			if parsed, err := NewSolanaAddressFromBase58(v.input); err == nil || err.Error() != v.refusal {
				t.Fatalf("%q answered %v (%v), want %q", v.input, err, parsed, v.refusal)
			}
		})
	}

	// No checksum: the corrupted key is another valid key; a Base58Check decoder would refuse it.
	corrupted, err := NewSolanaAddressFromBase58("4wBqpZM9xaSheZzJSMawUKKwhdpChKbZ5eu5ky4Vig2")
	if err != nil {
		t.Fatalf("a corrupted raw key was refused as if it carried a checksum: %v", err)
	}
	if want := "0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1eeb"; corrupted.Hex() != want {
		t.Fatalf("corrupted key decoded to %s, want %s", corrupted.Hex(), want)
	}
}
