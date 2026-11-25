package evmsweep

import (
	"errors"
	"strings"
	"testing"

	"fiatless/internal/models"
)

// Folding base58check yields a string no address equals, so a mutex built on it silently stops excluding.
func TestAddressFoldingIsAPropertyOfTheChain(t *testing.T) {
	t.Parallel()
	const tronAddress = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"

	if got := TronProfile.comparableAddress(tronAddress); got != tronAddress {
		t.Fatalf("Tron address was folded: %q -> %q", tronAddress, got)
	}
	if !TronProfile.validAddress(TronProfile.comparableAddress(tronAddress)) {
		t.Fatal("a valid Tron address did not survive its own comparison form")
	}
	// EVM must still fold: the lane mutex matches a checksummed address against its stored lowercase form.
	const checksummed = "0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B"
	folded := EIP155Profile.comparableAddress(checksummed)
	if folded != strings.ToLower(checksummed) {
		t.Fatalf("EVM address was not folded: %q", folded)
	}
	if !EIP155Profile.validAddress(folded) {
		t.Fatal("a folded EVM address failed its own shape check")
	}
	if EIP155Profile.validAddress(checksummed) {
		t.Fatal("a mixed-case EVM address passed the canonical shape check")
	}

	// SQL and Go must fold alike, or a bound parameter and its column compare in different forms.
	if EIP155Profile.addressExpression("x") != "lower(x)" {
		t.Fatal("the EVM SQL expression does not fold")
	}
	if TronProfile.addressExpression("x") != "x" {
		t.Fatal("the Tron SQL expression folds")
	}
}

// EqualFold on a Tron pair would let a custody gate pass on a mismatch.
func TestAddressEqualityIsExactWhereCaseMatters(t *testing.T) {
	t.Parallel()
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

// A `reference::bigint` cast raises 22P02 on a Tron reference and aborts the whole transaction.
func TestChainIDIsDerivedNotCast(t *testing.T) {
	t.Parallel()
	chainID, err := EIP155Profile.chainIDFrom("56")
	if err != nil || chainID != 56 {
		t.Fatalf("EIP-155 chain id = %d, %v; want 56, nil", chainID, err)
	}
	// Tron has no EIP-155 fence. Zero, not an error, and not a parse attempt.
	chainID, err = TronProfile.chainIDFrom("0x2b6653dc")
	if err != nil || chainID != 0 {
		t.Fatalf("Tron chain id = %d, %v; want 0, nil", chainID, err)
	}
	// An error, not zero: zero means "this chain has no fence".
	if _, err := EIP155Profile.chainIDFrom("not-a-number"); err == nil {
		t.Fatal("a malformed EIP-155 reference produced no error")
	}
	if _, err := EIP155Profile.chainIDFrom("0"); err == nil {
		t.Fatal("chain id zero was accepted as an EIP-155 fence")
	}
}

// ChainID is only the EIP-155 replay fence, never a general network id.
func TestPolicyIdentityFieldsAreMutuallyExclusive(t *testing.T) {
	t.Parallel()
	// normalized() first, as NewPolicySet does: that is where the freshness defaults are applied.
	base := AssetPolicy{
		AssetKey: "eth", MinimumSweepAmount: "0.01", RetainAmount: "0",
	}.normalized()

	evm := base
	evm.ChainID = 1
	if err := evm.validate(); err != nil {
		t.Fatalf("a valid EVM policy was refused: %v", err)
	}
	// An empty namespace must mean eip155, or existing policy literals silently stop resolving.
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

// Policies differing only by namespace must hash apart, or a session could be planned under another family's policy.
func TestPolicyDigestSeparatesFamilies(t *testing.T) {
	t.Parallel()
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

func TestPolicySetKeysByNetworkNotChainID(t *testing.T) {
	t.Parallel()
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
	if evmPolicy.MinimumSweepAmount != "1" || tronPolicy.MinimumSweepAmount != "5" {
		t.Fatalf("policies collided: EVM=%q Tron=%q",
			evmPolicy.MinimumSweepAmount, tronPolicy.MinimumSweepAmount)
	}
}

func TestTokenStandardsAreRefusedAcrossFamilies(t *testing.T) {
	t.Parallel()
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
	// TRC-10 has its own message type and no encoder, so its plan would reach the signer unserializable.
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

// An `evm-<n>` code's suffix must equal the runtime reference, which the pattern cannot express.
func TestChainCodeCrossChecksTheReference(t *testing.T) {
	t.Parallel()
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

func TestHashShapesStayDiscriminated(t *testing.T) {
	t.Parallel()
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

// A family missing from this inner join vanishes, and the drift finaliser then fails its sessions.
func TestFamilyJoinCoversEveryProfile(t *testing.T) {
	t.Parallel()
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

func TestFamilyAddressExpressionMatchesTheProfiles(t *testing.T) {
	t.Parallel()
	expression := familyAddressExpression("family", "signer.main_address")
	if !strings.Contains(expression, "family.fold_case") ||
		!strings.Contains(expression, "lower(signer.main_address)") {
		t.Fatalf("the family address expression is not fold-conditional: %s", expression)
	}
	if !strings.Contains(expression, "ELSE signer.main_address") {
		t.Fatalf("the family address expression has no exact branch: %s", expression)
	}
}

// An unknown namespace would select every chain's rows; case variants are refused too, as matching is exact.
func TestUnsupportedNamespaceFailsClosed(t *testing.T) {
	t.Parallel()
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
