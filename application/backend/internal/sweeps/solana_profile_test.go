package sweeps

import (
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"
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

// Token-2022 transfer hooks and fees change the arriving amount, so it is refused at policy validation.
func TestSolanaSweepsTheOriginalTokenProgramOnly(t *testing.T) {
	t.Parallel()
	if !Sweepable(models.AssetStandardSolanaSPL, SolanaProfile.Namespace) {
		t.Fatal("the original SPL Token Program is not sweepable on Solana")
	}
	if Sweepable(models.AssetStandardSolanaToken2022, SolanaProfile.Namespace) {
		t.Fatal("Token-2022 is sweepable, but nothing prices its transfer fee")
	}
	if !Sweepable(models.AssetStandardNative, SolanaProfile.Namespace) {
		t.Fatal("native SOL is not sweepable")
	}
	if Sweepable(models.AssetStandardSolanaSPL, TronProfile.Namespace) ||
		Sweepable(models.AssetStandardSolanaSPL, EIP155Profile.Namespace) {
		t.Fatal("an SPL asset is sweepable off Solana")
	}
	if got := TokenStandardFor(SolanaProfile); got != models.AssetStandardSolanaSPL {
		t.Fatalf("the Solana token standard is %q, want %q",
			got, models.AssetStandardSolanaSPL)
	}
	if got := TokenStandardFor(TronProfile); got != models.AssetStandardTronTRC20 {
		t.Fatalf("the Tron token standard became %q", got)
	}
	if got := TokenStandardFor(EIP155Profile); got != models.AssetStandardEVMERC20 {
		t.Fatalf("the EVM token standard became %q", got)
	}
}

// A prefix that disagrees with ingestion matches no row, and the lane silently finds nothing to sweep.
func TestTheSolanaAssetKeyPrefixMatchesTheCanonicalIdentity(t *testing.T) {
	t.Parallel()
	const mint = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
	want := "solana:TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA:" + mint
	if got := SolanaProfile.TokenAssetKey(mint); got != want {
		t.Fatalf("the Solana asset key is %q, want %q", got, want)
	}
	// Base58 is case-significant: a folded key names a different asset.
	mixed := SolanaProfile.TokenAssetKey(mint)
	if !strings.HasSuffix(mixed, mint) {
		t.Fatalf("the asset key rewrote the mint: %q", mixed)
	}
}

func TestASolanaSweepPolicyIsResolvable(t *testing.T) {
	t.Parallel()
	profile, err := ProfileFor(SolanaProfile.Namespace)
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
	// The reference is the CAIP-2 genesis prefix; the chain code matches no network.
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
	if err := SolanaProfile.ValidateChainCode(
		"solana-devnet", "EtWTRABZaYq6iMfeYKouRu166VU2xqa1",
	); err != nil {
		t.Fatalf("the canonical Solana chain code is refused: %v", err)
	}
	if err := SolanaProfile.ValidateChainCode("tron", ""); err == nil {
		t.Fatal("a Tron chain code passed as Solana")
	}
}
