package sweeps

import (
	"strings"
	"testing"
)

// Base58 includes 'T', so only length separates Tron (34 chars) from Solana (35+).
func TestTheThreeAddressBandsDoNotOverlap(t *testing.T) {
	t.Parallel()
	profiles := map[string]ProtocolProfile{
		"EVM":    EIP155Profile,
		"Tron":   TronProfile,
		"Solana": SolanaProfile,
	}
	samples := map[string]string{
		"a Solana pubkey":             "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v",
		"a Solana program":            "TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA",
		"a Tron address":              "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t",
		"an EVM address":              "0xab5801a7d398351b8be11c439e05c5b3259aec9b",
		"a truncated Tron address":    "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6",
		"a Tron-length base58 string": "aR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t",
	}
	for sample, address := range samples {
		matched := make([]string, 0, len(profiles))
		for family, profile := range profiles {
			if profile.ValidAddress(address) {
				matched = append(matched, family)
			}
		}
		if len(matched) > 1 {
			t.Errorf("%s (%q) is a valid address on %v; a value that belongs to two "+
				"families makes every family-scoped predicate ambiguous",
				sample, address, matched)
		}
	}
	for _, address := range []string{
		"TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6", "aR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t",
	} {
		for family, profile := range profiles {
			if profile.ValidAddress(address) {
				t.Errorf("%q is a valid %s address", address, family)
			}
		}
	}
}

func TestTheSolanaProfileRefusesWhatASweepMustNeverName(t *testing.T) {
	t.Parallel()
	accepted := "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
	if !SolanaProfile.CanonicalStoredAddress(accepted) {
		t.Fatalf("%q is not a canonical stored Solana address", accepted)
	}
	// Base58 is case-significant: folding would let a custody check pass on a different account.
	if SolanaProfile.ComparableAddress(accepted) != accepted {
		t.Fatal("the Solana profile folds case")
	}
	if SolanaProfile.SameAddress(accepted, strings.ToLower(accepted)) {
		t.Fatal("the Solana profile treats two spellings as one account")
	}
	// A lowercased spelling is not listed: it is a different valid account, not a malformed one.
	for name, address := range map[string]string{
		"the incinerator":    SolanaProfile.BurnAddress,
		"the system program": "11111111111111111111111111111111",
		"a Tron address":     "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t",
		"an EVM address":     "0xab5801a7d398351b8be11c439e05c5b3259aec9b",
		"an empty address":   "",
		"a base58 string with an ambiguous character": "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDtl0",
	} {
		if SolanaProfile.CanonicalStoredAddress(address) {
			t.Errorf("the Solana profile admits %s (%q) as a canonical address",
				name, address)
		}
	}
}
