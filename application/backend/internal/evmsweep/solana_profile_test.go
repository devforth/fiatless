package evmsweep

import (
	"strings"
	"testing"

	"fiatless/internal/models"
	"fiatless/internal/testutil"
)

// TestSolanaProfileAgreesWithTheSchema pins the Go profile to the database.
//
// The address shape is held in two engines: as a POSIX regex inside
// acquire_evm_address_lane_lock and every sweep CHECK, and as a Go pattern here.
// They are the same literal on purpose -- a Go validator and a database
// predicate that disagree about what an address looks like produce a lane that
// selects rows the database then refuses, one row at a time, forever.
func TestSolanaProfileAgreesWithTheSchema(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	body := laneLockBody(t, db)

	for name, literal := range map[string]string{
		"the address shape": SolanaProfile.AddressPattern,
		"the burn address":  SolanaProfile.BurnAddress,
		"the namespace":     "'" + SolanaProfile.Namespace + "'",
	} {
		if !strings.Contains(body, literal) {
			t.Errorf("the address lane lock does not carry %s (%q):\n%s",
				name, literal, body)
		}
	}
}

// TestTheThreeAddressBandsDoNotOverlap is the property that lets one CHECK carry
// three families without any of them weakening another.
//
// Solana's alphabet SUBSUMES Tron's -- base58 includes 'T' -- so the only thing
// keeping "a malformed Tron address" and "a Solana address" distinguishable is
// the length band. Tron is exactly 34 characters; Solana starts at 35. If that
// floor is ever relaxed to base58's mathematical minimum of 32, this fails.
func TestTheThreeAddressBandsDoNotOverlap(t *testing.T) {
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
			if profile.validAddress(address) {
				matched = append(matched, family)
			}
		}
		if len(matched) > 1 {
			t.Errorf("%s (%q) is a valid address on %v; a value that belongs to two "+
				"families makes every family-scoped predicate ambiguous",
				sample, address, matched)
		}
	}
	// And the two malformed ones belong to nobody at all.
	for _, address := range []string{
		"TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6", "aR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t",
	} {
		for family, profile := range profiles {
			if profile.validAddress(address) {
				t.Errorf("%q is a valid %s address", address, family)
			}
		}
	}
}

// TestTheSolanaProfileRefusesWhatASweepMustNeverName covers the canonical-form
// rule the item lock and the signer boundary both go through.
func TestTheSolanaProfileRefusesWhatASweepMustNeverName(t *testing.T) {
	accepted := "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
	if !SolanaProfile.canonicalStoredAddress(accepted) {
		t.Fatalf("%q is not a canonical stored Solana address", accepted)
	}
	// Case is NOT folded. Two base58 strings differing in case are two accounts,
	// so a folded comparison would let a custody check pass on a mismatch.
	if SolanaProfile.comparableAddress(accepted) != accepted {
		t.Fatal("the Solana profile folds case")
	}
	if SolanaProfile.sameAddress(accepted, strings.ToLower(accepted)) {
		t.Fatal("the Solana profile treats two spellings as one account")
	}
	// A lowercased spelling is deliberately NOT in this list. On a non-folding
	// chain it is not a malformed address, it is a DIFFERENT one -- 44 legal
	// base58 characters naming an account nobody holds a key for. That it is a
	// different account is asserted above, by sameAddress; asserting it were
	// invalid would be asserting something untrue about base58.
	for name, address := range map[string]string{
		"the incinerator":    SolanaProfile.BurnAddress,
		"the system program": "11111111111111111111111111111111",
		"a Tron address":     "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t",
		"an EVM address":     "0xab5801a7d398351b8be11c439e05c5b3259aec9b",
		"an empty address":   "",
		"a base58 string with an ambiguous character": "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDtl0",
	} {
		if SolanaProfile.canonicalStoredAddress(address) {
			t.Errorf("the Solana profile admits %s (%q) as a canonical address",
				name, address)
		}
	}
}

// TestSolanaSweepsTheOriginalTokenProgramOnly states a limitation rather than
// letting it be discovered.
//
// Token-2022 supports transfer hooks and a transfer fee, so the amount that
// arrives is not necessarily the amount sent -- and a consolidation plan is
// built from the amount it expects to move. Refusing it by name is the honest
// answer until that is priced; the failure lands at policy validation with the
// standard named, not at settlement with an unattributable shortfall.
func TestSolanaSweepsTheOriginalTokenProgramOnly(t *testing.T) {
	if !sweepableStandards[models.AssetStandardSolanaSPL][SolanaProfile.Namespace] {
		t.Fatal("the original SPL Token Program is not sweepable on Solana")
	}
	if sweepableStandards[models.AssetStandardSolanaToken2022][SolanaProfile.Namespace] {
		t.Fatal("Token-2022 is sweepable, but nothing prices its transfer fee")
	}
	if !sweepableStandards[models.AssetStandardNative][SolanaProfile.Namespace] {
		t.Fatal("native SOL is not sweepable")
	}
	// The standards must not leak across families: an SPL policy on Tron would
	// plan against a mint that is not a contract there.
	if sweepableStandards[models.AssetStandardSolanaSPL][TronProfile.Namespace] ||
		sweepableStandards[models.AssetStandardSolanaSPL][EIP155Profile.Namespace] {
		t.Fatal("an SPL asset is sweepable off Solana")
	}
	if got := tokenStandardFor(SolanaProfile); got != models.AssetStandardSolanaSPL {
		t.Fatalf("the Solana token standard is %q, want %q",
			got, models.AssetStandardSolanaSPL)
	}
	// And the other two families' answers did not move.
	if got := tokenStandardFor(TronProfile); got != models.AssetStandardTronTRC20 {
		t.Fatalf("the Tron token standard became %q", got)
	}
	if got := tokenStandardFor(EIP155Profile); got != models.AssetStandardEVMERC20 {
		t.Fatalf("the EVM token standard became %q", got)
	}
}

// TestTheSolanaAssetKeyPrefixMatchesTheCanonicalIdentity ties the profile to
// internal/assets.
//
// The planning and observation paths re-derive an asset key from the mint and
// compare it to the stored one. A prefix that disagreed with what the ingestion
// side writes would not error: it would match no row, and the lane would report
// "no eligible item" forever.
func TestTheSolanaAssetKeyPrefixMatchesTheCanonicalIdentity(t *testing.T) {
	const mint = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
	want := "solana:TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA:" + mint
	if got := SolanaProfile.tokenAssetKey(mint); got != want {
		t.Fatalf("the Solana asset key is %q, want %q", got, want)
	}
	// It must not fold the mint: base58 is case significant, and a folded key
	// would name a different asset.
	mixed := SolanaProfile.tokenAssetKey(mint)
	if !strings.HasSuffix(mixed, mint) {
		t.Fatalf("the asset key rewrote the mint: %q", mixed)
	}
}

// TestASolanaSweepPolicyIsResolvable exercises the validation every candidate
// query's policy goes through, on the Solana namespace.
func TestASolanaSweepPolicyIsResolvable(t *testing.T) {
	profile, err := profileFor(SolanaProfile.Namespace)
	if err != nil {
		t.Fatalf("the Solana namespace is not a supported sweep protocol: %v", err)
	}
	if !profile.FeePayerIsSeparate {
		t.Fatal("the Solana profile does not record that its fee payer is separate; " +
			"settlement would compare a sweep against the wrong address")
	}
	for family, other := range map[string]ProtocolProfile{
		"EVM": EIP155Profile, "Tron": TronProfile,
	} {
		if other.FeePayerIsSeparate {
			t.Errorf("%s claims a separate fee payer; its signer pays its own fee", family)
		}
	}

	policy := AssetPolicy{
		Namespace: SolanaProfile.Namespace,
		Reference: "EtWTRABZaYq6iMfeYKouRu166VU2xqa1",
	}
	if err := policy.validateProtocol(); err != nil {
		t.Fatalf("a Solana sweep policy on a devnet reference is invalid: %v", err)
	}
	// The reference is the CAIP-2 genesis prefix, not the chain code. Confusing
	// the two yields a query that matches no network and sweeps nothing.
	wrong := AssetPolicy{Namespace: SolanaProfile.Namespace, Reference: "solana-devnet"}
	if err := wrong.validateProtocol(); err == nil {
		t.Fatal("a chain code was accepted as a Solana runtime reference")
	}
	fenced := AssetPolicy{
		Namespace: SolanaProfile.Namespace,
		Reference: "EtWTRABZaYq6iMfeYKouRu166VU2xqa1",
		ChainID:   1,
	}
	if err := fenced.validateProtocol(); err == nil {
		t.Fatal("a Solana policy carried an EIP-155 chain id")
	}
	if !validReplayFenceForProfile(SolanaProfile, 0) {
		t.Fatal("a Solana item with no EIP-155 fence is rejected")
	}
	if validReplayFenceForProfile(SolanaProfile, 1) {
		t.Fatal("a Solana item carrying an EIP-155 chain id is accepted")
	}
	if err := SolanaProfile.validateChainCode(
		"solana-devnet", "EtWTRABZaYq6iMfeYKouRu166VU2xqa1",
	); err != nil {
		t.Fatalf("the canonical Solana chain code is refused: %v", err)
	}
	if err := SolanaProfile.validateChainCode("tron", ""); err == nil {
		t.Fatal("a Tron chain code passed as Solana")
	}
}
