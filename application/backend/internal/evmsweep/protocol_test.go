package evmsweep

import (
	"errors"
	"strings"
	"testing"

	"fiatless/internal/models"
)

// TestAddressFoldingIsAPropertyOfTheChain is the central regression.
//
// Two case-folding bugs on money predicates were already found in this codebase.
// Both had the same cause: lower() written by habit rather than because the chain
// called for it. On EVM the fold is a no-op. On base58check it produces a string
// that is not an address and that no valid address can ever equal -- so the fold
// does not fail loudly, it matches nothing, and a mutex built on it silently
// stops mutexing.
func TestAddressFoldingIsAPropertyOfTheChain(t *testing.T) {
	const tronAddress = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"

	if got := TronProfile.comparableAddress(tronAddress); got != tronAddress {
		t.Fatalf("Tron address was folded: %q -> %q", tronAddress, got)
	}
	if !TronProfile.validAddress(TronProfile.comparableAddress(tronAddress)) {
		t.Fatal("a valid Tron address did not survive its own comparison form")
	}
	// And the fold must still happen for EVM, or the lane mutex stops matching a
	// checksummed address against its stored lowercase form.
	const checksummed = "0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B"
	folded := EIP155Profile.comparableAddress(checksummed)
	if folded != strings.ToLower(checksummed) {
		t.Fatalf("EVM address was not folded: %q", folded)
	}
	if !EIP155Profile.validAddress(folded) {
		t.Fatal("a folded EVM address failed its own shape check")
	}
	// The unfolded form must NOT pass: the canonical stored form is lowercase, so
	// accepting mixed case here would let a value through that compares unequal
	// to every stored row.
	if EIP155Profile.validAddress(checksummed) {
		t.Fatal("a mixed-case EVM address passed the canonical shape check")
	}

	// SQL and Go must agree about the fold, or a bound parameter and its column
	// end up in different comparison forms.
	if EIP155Profile.addressExpression("x") != "lower(x)" {
		t.Fatal("the EVM SQL expression does not fold")
	}
	if TronProfile.addressExpression("x") != "x" {
		t.Fatal("the Tron SQL expression folds")
	}
}

// TestAddressEqualityIsExactWhereCaseMatters proves sameAddress replaced
// strings.EqualFold with the right comparison per family.
//
// EqualFold on a Tron pair would treat two different addresses as the same one,
// so a custody gate comparing a source address to its wallet address would pass
// on a mismatch.
func TestAddressEqualityIsExactWhereCaseMatters(t *testing.T) {
	const lower = "tr7nhqjekqxgtci8q8zy4pl8otszgjlj6t"
	const mixed = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"

	if TronProfile.sameAddress(lower, mixed) {
		t.Fatal("Tron address equality folded case")
	}
	if !EIP155Profile.sameAddress(
		"0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B",
		"0xab5801a7d398351b8be11c439e05c5b3259aec9b",
	) {
		t.Fatal("EVM address equality became case-sensitive")
	}
}

// TestChainIDIsDerivedNotCast covers the replacement for `reference::bigint`.
//
// That cast raised 22P02 on a Tron reference, which aborts the entire
// transaction with a malformed-input error naming neither the chain nor the
// query -- a failure that would have been very hard to attribute.
func TestChainIDIsDerivedNotCast(t *testing.T) {
	chainID, err := EIP155Profile.chainIDFrom("56")
	if err != nil || chainID != 56 {
		t.Fatalf("EIP-155 chain id = %d, %v; want 56, nil", chainID, err)
	}
	// Tron has no EIP-155 fence. Zero, not an error, and not a parse attempt.
	chainID, err = TronProfile.chainIDFrom("0x2b6653dc")
	if err != nil || chainID != 0 {
		t.Fatalf("Tron chain id = %d, %v; want 0, nil", chainID, err)
	}
	// A malformed EVM reference must be an error rather than a zero, because
	// zero is the value that means "this chain has no fence".
	if _, err := EIP155Profile.chainIDFrom("not-a-number"); err == nil {
		t.Fatal("a malformed EIP-155 reference produced no error")
	}
	if _, err := EIP155Profile.chainIDFrom("0"); err == nil {
		t.Fatal("chain id zero was accepted as an EIP-155 fence")
	}
}

// TestPolicyIdentityFieldsAreMutuallyExclusive pins the "not applicable is zero,
// never absent" rule on the Go side.
//
// ChainID means one thing only: the EIP-155 replay fence carried in the signed
// bytes. Letting it double as a general network id is what
// assert_sweep_chain_identity_pairing exists in the schema to prevent, and the
// same conflation in Go would defeat it before the row was ever written.
func TestPolicyIdentityFieldsAreMutuallyExclusive(t *testing.T) {
	// normalized() first: NewPolicySet normalizes before validating, and the
	// freshness defaults are only applied there.
	base := AssetPolicy{
		AssetKey: "eth", MinimumSweepAmount: "0.01", RetainAmount: "0",
	}.normalized()

	evm := base
	evm.ChainID = 1
	if err := evm.validate(); err != nil {
		t.Fatalf("a valid EVM policy was refused: %v", err)
	}
	// Empty namespace must keep meaning eip155, or every existing deployment's
	// policy literal silently stops resolving.
	if evm.namespaceOrDefault() != EIP155Profile.Namespace ||
		evm.reference() != "1" {
		t.Fatalf("default namespace/reference = %q/%q",
			evm.namespaceOrDefault(), evm.reference())
	}

	evmWithReference := evm
	evmWithReference.Reference = "1"
	if err := evmWithReference.validate(); err == nil {
		t.Fatal("an EVM policy carrying a redundant reference was accepted")
	}

	tron := base
	tron.Namespace = TronProfile.Namespace
	tron.Reference = "0x2b6653dc"
	if err := tron.validate(); err != nil {
		t.Fatalf("a valid Tron policy was refused: %v", err)
	}

	tronWithChainID := tron
	tronWithChainID.ChainID = 1
	if err := tronWithChainID.validate(); err == nil {
		t.Fatal("a Tron policy carrying an EIP-155 chain id was accepted")
	}

	tronBadReference := tron
	tronBadReference.Reference = "tron-nile" // the chain code, not the reference
	if err := tronBadReference.validate(); err == nil {
		t.Fatal("a Tron policy referencing a chain code was accepted")
	}

	unknown := base
	unknown.Namespace = "solana"
	unknown.Reference = "anything"
	if err := unknown.validate(); err == nil {
		t.Fatal("a policy for an unsupported namespace was accepted")
	}
}

// TestPolicyDigestSeparatesFamilies is why the digest schema version had to move
// to 3.
//
// The digest is written into every plan's fee_policy_digest and into the session
// digest, and planning refuses when the two disagree. Two policies differing
// only by namespace hashing identically would let a session queued under an EVM
// policy be planned under a Tron one -- with the wrong minimum, retain amount,
// and fee model.
func TestPolicyDigestSeparatesFamilies(t *testing.T) {
	evm := AssetPolicy{
		ChainID: 1, AssetKey: "usdt", MinimumSweepAmount: "1", RetainAmount: "0",
	}
	tron := AssetPolicy{
		Namespace: TronProfile.Namespace, Reference: "0x2b6653dc",
		AssetKey: "usdt", MinimumSweepAmount: "1", RetainAmount: "0",
	}

	evmDigest, err := evm.digest()
	if err != nil {
		t.Fatalf("digest EVM policy: %v", err)
	}
	tronDigest, err := tron.digest()
	if err != nil {
		t.Fatalf("digest Tron policy: %v", err)
	}
	if evmDigest == tronDigest {
		t.Fatal("policies for different families produced the same digest")
	}
}

// TestPolicySetKeysByNetworkNotChainID proves two families can hold a policy for
// the same asset key at once. Keyed by chain id, Tron had no key at all.
func TestPolicySetKeysByNetworkNotChainID(t *testing.T) {
	set, err := NewPolicySet([]AssetPolicy{
		{ChainID: 1, AssetKey: "usdt", MinimumSweepAmount: "1", RetainAmount: "0"},
		{Namespace: TronProfile.Namespace, Reference: "0x2b6653dc",
			AssetKey: "usdt", MinimumSweepAmount: "5", RetainAmount: "0"},
	})
	if err != nil {
		t.Fatalf("build a two-family policy set: %v", err)
	}

	decimals := 6
	evmPolicy, _, err := set.resolve(
		EIP155Profile.Namespace, "1", "usdt", models.AssetStandardEVMERC20, &decimals,
	)
	if err != nil {
		t.Fatalf("resolve the EVM policy: %v", err)
	}
	tronPolicy, _, err := set.resolve(
		TronProfile.Namespace, "0x2b6653dc", "usdt",
		models.AssetStandardTronTRC20, &decimals,
	)
	if err != nil {
		t.Fatalf("resolve the Tron policy: %v", err)
	}
	// Distinct entries, not one shadowing the other.
	if evmPolicy.MinimumSweepAmount != "1" || tronPolicy.MinimumSweepAmount != "5" {
		t.Fatalf("policies collided: EVM=%q Tron=%q",
			evmPolicy.MinimumSweepAmount, tronPolicy.MinimumSweepAmount)
	}
}

// TestTokenStandardsAreRefusedAcrossFamilies proves the standard check binds to
// the family in both directions.
//
// The original check was `standard == models.AssetStandardEVMERC20`, a fixed
// constant. Widening it to a flat list of accepted standards would have let a
// TRC-20 asset be planned on an EVM network -- encoding a contract call against
// an address that is not a contract there -- and an ERC-20 asset on Tron.
func TestTokenStandardsAreRefusedAcrossFamilies(t *testing.T) {
	decimals := 6
	set, err := NewPolicySet([]AssetPolicy{
		{ChainID: 1, AssetKey: "usdt", MinimumSweepAmount: "1", RetainAmount: "0"},
		{Namespace: TronProfile.Namespace, Reference: "0x2b6653dc",
			AssetKey: "usdt", MinimumSweepAmount: "1", RetainAmount: "0"},
	})
	if err != nil {
		t.Fatalf("build the policy set: %v", err)
	}

	if _, _, err := set.resolve(
		TronProfile.Namespace, "0x2b6653dc", "usdt",
		models.AssetStandardEVMERC20, &decimals,
	); err == nil {
		t.Fatal("an ERC-20 asset was accepted on Tron")
	}
	if _, _, err := set.resolve(
		EIP155Profile.Namespace, "1", "usdt",
		models.AssetStandardTronTRC20, &decimals,
	); err == nil {
		t.Fatal("a TRC-20 asset was accepted on an EVM network")
	}
	// TRC-10 is a native protocol transfer with its own message type and no
	// encoder, so admitting it would let a plan reach the signer unserializable.
	if _, _, err := set.resolve(
		TronProfile.Namespace, "0x2b6653dc", "usdt",
		models.AssetStandardTronTRC10, &decimals,
	); err == nil {
		t.Fatal("a TRC-10 asset was accepted with no transfer encoder")
	}

	if tokenStandardFor(TronProfile) != models.AssetStandardTronTRC20 ||
		tokenStandardFor(EIP155Profile) != models.AssetStandardEVMERC20 {
		t.Fatal("the family token standard is wrong")
	}
}

// TestChainCodeCrossChecksTheReference keeps the one predicate the regex cannot
// express: a generic `evm-<n>` code's suffix must equal the runtime reference,
// so a network cannot claim one chain id in its code and another in its identity.
func TestChainCodeCrossChecksTheReference(t *testing.T) {
	if err := EIP155Profile.validateChainCode("evm-56", "56"); err != nil {
		t.Fatalf("a consistent evm- code was refused: %v", err)
	}
	if err := EIP155Profile.validateChainCode("evm-56", "1"); err == nil {
		t.Fatal("an evm- code disagreeing with its reference was accepted")
	}
	if err := EIP155Profile.validateChainCode("ethereum", "1"); err != nil {
		t.Fatalf("a named EVM chain was refused: %v", err)
	}
	if err := EIP155Profile.validateChainCode("tron", "1"); err == nil {
		t.Fatal("a Tron chain code was accepted as EVM")
	}
	for _, code := range []string{"tron", "tron-nile"} {
		if err := TronProfile.validateChainCode(code, "0x2b6653dc"); err != nil {
			t.Fatalf("Tron chain code %q was refused: %v", code, err)
		}
	}
	if err := TronProfile.validateChainCode("ethereum", "0x2b6653dc"); err == nil {
		t.Fatal("an EVM chain code was accepted as Tron")
	}
}

// TestHashShapesStayDiscriminated proves the two families' reference shapes
// cannot both match one value. An undiscriminated union would mean a row no
// longer states which chain it came from.
func TestHashShapesStayDiscriminated(t *testing.T) {
	for _, value := range []string{"1", "56", "0x2b6653dc"} {
		evm := matchesPOSIX(EIP155Profile.ReferencePattern, value)
		tron := matchesPOSIX(TronProfile.ReferencePattern, value)
		if evm && tron {
			t.Fatalf("reference %q matches both families", value)
		}
	}
	for _, value := range []string{
		"0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B",
		"0xab5801a7d398351b8be11c439e05c5b3259aec9b",
		"TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t",
	} {
		evm := matchesPOSIX(EIP155Profile.AddressPattern, value)
		tron := matchesPOSIX(TronProfile.AddressPattern, value)
		if evm && tron {
			t.Fatalf("address %q matches both families", value)
		}
	}
}

// TestFamilyJoinCoversEveryProfile guards the mixed-family queries.
//
// familyJoinSQL is an inner join, so a family missing from its VALUES list makes
// every row of that family vanish from the query. In
// finalizeOneAuthoritativeDriftSession the join sits inside a NOT EXISTS, where
// vanishing means the session looks like it LOST its authority and gets failed
// for policy drift -- so a missing row does not skip work, it destroys it.
func TestFamilyJoinCoversEveryProfile(t *testing.T) {
	clause := familyJoinSQL("family")
	for namespace, profile := range supportedProfiles {
		for _, required := range []string{
			"'" + namespace + "'",
			"'" + profile.ReferencePattern + "'",
			"'" + profile.ChainCodePattern + "'",
			"'" + profile.BurnAddress + "'",
		} {
			if !strings.Contains(clause, required) {
				t.Fatalf("the family join omits %s for %s", required, namespace)
			}
		}
	}
	// Byte-stable across calls: an unstable query string defeats the plan cache
	// and makes the statement unrecognisable in logs.
	if clause != familyJoinSQL("family") {
		t.Fatal("the family join is not deterministic")
	}
	if !strings.Contains(clause, "fold_case") {
		t.Fatal("the family join does not carry the address fold")
	}

	streams := familyStreamJoinSQL("stream_family", "stream_runtime")
	for _, profile := range supportedProfiles {
		if !strings.Contains(streams, "'"+profile.CheckpointStream+"'") {
			t.Fatalf("the stream join omits %q", profile.CheckpointStream)
		}
	}
}

// TestFamilyAddressExpressionMatchesTheProfiles proves the SQL CASE and the Go
// fold cannot disagree: both must fold exactly when FoldAddressCase is set.
func TestFamilyAddressExpressionMatchesTheProfiles(t *testing.T) {
	expression := familyAddressExpression("family", "signer.main_address")
	if !strings.Contains(expression, "family.fold_case") ||
		!strings.Contains(expression, "lower(signer.main_address)") {
		t.Fatalf("the family address expression is not fold-conditional: %s", expression)
	}
	// The unfolded branch must be present too, or the CASE silently folds
	// everything -- which is the original bug wearing a CASE.
	if !strings.Contains(expression, "ELSE signer.main_address") {
		t.Fatalf("the family address expression has no exact branch: %s", expression)
	}
}

// TestUnsupportedNamespaceFailsClosed proves an unknown namespace is an error
// rather than an unscoped query. An empty namespace reaching SQL would select
// every chain's rows at once.
//
// "solana" used to be one of the exemplars here and is now supported, and
// "xrpl" has just followed it — which is exactly why the negative list is paired
// with a positive one: a list of refusals alone cannot tell "this family was
// deliberately admitted" from "this test stopped covering anything".
//
// The CASE variants stay refused on purpose. A namespace is compared exactly
// against chain_runtime_identities, so admitting "XRPL" would resolve a profile
// for a value no row can ever hold.
func TestUnsupportedNamespaceFailsClosed(t *testing.T) {
	for _, namespace := range []string{
		"", "bip122", "cosmos", "EIP155", "SOLANA", "XRPL",
	} {
		_, err := profileFor(namespace)
		if err == nil || !errors.Is(err, ErrPolicyUnavailable) {
			t.Fatalf("namespace %q: err = %v, want ErrPolicyUnavailable", namespace, err)
		}
	}
	for _, namespace := range []string{
		EIP155Profile.Namespace, TronProfile.Namespace, SolanaProfile.Namespace,
		XRPLProfile.Namespace,
	} {
		profile, err := profileFor(namespace)
		if err != nil {
			t.Fatalf("namespace %q does not resolve to a profile: %v", namespace, err)
		}
		if profile.Namespace != namespace {
			t.Fatalf("namespace %q resolved to the %q profile", namespace, profile.Namespace)
		}
	}
}
