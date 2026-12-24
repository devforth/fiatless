package sweeps

import (
	"errors"
	"strings"
	"testing"
)

// Folding base58check yields a string no address equals, so a mutex built on it silently stops excluding.
func TestAddressFoldingIsAPropertyOfTheChain(t *testing.T) {
	t.Parallel()
	const tronAddress = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"

	if got := TronProfile.ComparableAddress(tronAddress); got != tronAddress {
		t.Fatalf("Tron address was folded: %q -> %q", tronAddress, got)
	}
	// EVM must still fold: the lane mutex matches a checksummed address against its stored lowercase form.
	const checksummed = "0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B"
	folded := EIP155Profile.ComparableAddress(checksummed)
	if folded != strings.ToLower(checksummed) {
		t.Fatalf("EVM address was not folded: %q", folded)
	}

	// SQL and Go must fold alike, or a bound parameter and its column compare in different forms.
	if EIP155Profile.AddressExpression("x") != "lower(x)" {
		t.Fatal("the EVM SQL expression does not fold")
	}
	if TronProfile.AddressExpression("x") != "x" {
		t.Fatal("the Tron SQL expression folds")
	}
}

// EqualFold on a base58 pair would let a custody gate pass on another account.
func TestAddressEqualityIsExactWhereCaseMatters(t *testing.T) {
	t.Parallel()
	const lower = "tr7nhqjekqxgtci8q8zy4pl8otszgjlj6t"
	const mixed = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"

	if TronProfile.SameAddress(lower, mixed) {
		t.Fatal("Tron address equality folded case")
	}
	const solana = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
	if SolanaProfile.SameAddress(solana, strings.ToLower(solana)) {
		t.Fatal("Solana address equality folded case")
	}
	if !EIP155Profile.SameAddress(
		"0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B",
		"0xab5801a7d398351b8be11c439e05c5b3259aec9b",
	) {
		t.Fatal("EVM address equality became case-sensitive")
	}
}

// An unknown namespace would select every chain's rows; case variants are refused too, as matching is exact.
func TestUnsupportedNamespaceFailsClosed(t *testing.T) {
	t.Parallel()
	for _, namespace := range []string{
		"", "bip122", "cosmos", "EIP155", "SOLANA", "XRPL",
	} {
		_, err := ProfileFor(namespace)
		if err == nil || !errors.Is(err, ErrPolicyUnavailable) {
			t.Fatalf("namespace %q: err = %v, want ErrPolicyUnavailable", namespace, err)
		}
	}
	for _, namespace := range []string{
		EIP155Profile.Namespace, TronProfile.Namespace, SolanaProfile.Namespace,
		XRPLProfile.Namespace,
	} {
		profile, err := ProfileFor(namespace)
		if err != nil {
			t.Fatalf("namespace %q does not resolve to a profile: %v", namespace, err)
		}
		if profile.Namespace != namespace {
			t.Fatalf("namespace %q resolved to the %q profile", namespace, profile.Namespace)
		}
	}
}
