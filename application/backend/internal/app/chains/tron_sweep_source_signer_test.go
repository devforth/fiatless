package chains

import (
	"errors"
	"strings"
	"testing"

	"fiatless/internal/evmsweep"
	"fiatless/internal/tronoutbound"
	keywallet "fiatless/pkg/wallet"

	"github.com/google/uuid"
)

// tronSweepResolverFixture builds a resolver over a real BIP-44 generator and
// returns the identity that legitimately matches wallet index 7, so every
// rejection test below differs from the accepted case by exactly one field.
type tronSweepResolverFixture struct {
	resolver evmsweep.TronSourceSignerResolver
	identity evmsweep.SourceSignerIdentity
}

func newTronSweepResolverFixture(t *testing.T) tronSweepResolverFixture {
	t.Helper()
	generator := keywallet.NewBIP44KeyGenerator(evmSweepResolverTestMnemonic, "")
	blockchainID := uuid.New()
	resolver, err := NewTronSweepSourceSignerResolver(blockchainID, generator)
	if err != nil {
		t.Fatalf("build the Tron sweep resolver: %v", err)
	}

	// Derive the address the resolver will derive, so the fixture asserts against
	// the real derivation rather than a hardcoded string that could drift from it.
	const walletIndex = uint32(7)
	key, err := generator.CreatePrivateKey(tronSweepCoinType, 0, 0, walletIndex)
	if err != nil {
		t.Fatalf("derive the expected key: %v", err)
	}
	signer, err := tronoutbound.NewKeySigner(key)
	if err != nil {
		t.Fatalf("derive the expected address: %v", err)
	}

	return tronSweepResolverFixture{
		resolver: resolver,
		identity: evmsweep.SourceSignerIdentity{
			Role:            evmsweep.SignerRoleDepositWallet,
			ProjectID:       uuid.New(),
			BlockchainID:    blockchainID,
			EVMSweepItemID:  uuid.New(),
			DepositWalletID: uuid.New(),
			WalletID:        uuid.New(),
			WalletMetaID:    uuid.New(),
			// Zero, not a chain id: Tron has none, and the resolver refuses a
			// non-zero value rather than ignoring it.
			EIP155ChainID:  0,
			CoinType:       tronSweepCoinType,
			WalletIndex:    walletIndex,
			DerivationPath: "m/44'/195'/0'/0/7",
			SourceAddress:  signer.Address(),
		},
	}
}

// TestTronResolverProvesTheKeyOwnsTheRecordedAddress is the custody check.
//
// tronoutbound's builder takes the transaction's `from` from signer.Address(), so
// the key the resolver returns IS the address that will spend. If a wallet index
// had been re-pointed, deriving and trusting the result would produce a valid
// signature for the wrong address and nothing downstream would notice — the
// signed bytes would be internally consistent and would move a stranger's funds.
//
// So the resolver compares the DERIVED address against the one the sweep item
// recorded, and this test is that comparison failing when it should.
func TestTronResolverProvesTheKeyOwnsTheRecordedAddress(t *testing.T) {
	fixture := newTronSweepResolverFixture(t)

	resolved, err := fixture.resolver.ResolveTronSourceSigner(
		t.Context(), fixture.identity,
	)
	if err != nil {
		t.Fatalf("a matching identity was refused: %v", err)
	}
	if resolved.Address() != fixture.identity.SourceAddress {
		t.Fatalf("resolved address = %q, want %q",
			resolved.Address(), fixture.identity.SourceAddress)
	}

	// A different wallet's address on the same index must be refused.
	mismatched := fixture.identity
	mismatched.SourceAddress = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
	if _, err := fixture.resolver.ResolveTronSourceSigner(
		t.Context(), mismatched,
	); !errors.Is(err, evmsweep.ErrSourceSignerMismatch) {
		t.Fatalf("a foreign address resolved to %v, want ErrSourceSignerMismatch", err)
	}

	// And a different index against the same address: the derivation moves, the
	// recorded address does not, so the comparison must catch it.
	movedIndex := fixture.identity
	movedIndex.WalletIndex = fixture.identity.WalletIndex + 1
	if _, err := fixture.resolver.ResolveTronSourceSigner(
		t.Context(), movedIndex,
	); !errors.Is(err, evmsweep.ErrSourceSignerMismatch) {
		t.Fatalf("a moved wallet index resolved to %v, want ErrSourceSignerMismatch", err)
	}
}

// TestTronResolverRefusesAnAccountModelIdentity proves the resolver will not hand
// a Tron key to an identity built for another family.
//
// A non-zero EIP155ChainID means the identity came from an account-model chain
// where that value is a real replay fence. Returning a Tron key for it would
// either sign bytes no EVM node accepts, or — worse — feed a Tron key into an EVM
// signing path that would then sign with a fence the key knows nothing about.
func TestTronResolverRefusesAnAccountModelIdentity(t *testing.T) {
	fixture := newTronSweepResolverFixture(t)

	for name, mutate := range map[string]func(*evmsweep.SourceSignerIdentity){
		"an EIP-155 chain id": func(id *evmsweep.SourceSignerIdentity) {
			id.EIP155ChainID = 56
		},
		"the EVM coin type": func(id *evmsweep.SourceSignerIdentity) {
			id.CoinType = 60
		},
		"a foreign blockchain": func(id *evmsweep.SourceSignerIdentity) {
			id.BlockchainID = uuid.New()
		},
		"no derivation path": func(id *evmsweep.SourceSignerIdentity) {
			id.DerivationPath = ""
		},
		"no source address": func(id *evmsweep.SourceSignerIdentity) {
			id.SourceAddress = ""
		},
		"no item": func(id *evmsweep.SourceSignerIdentity) {
			id.EVMSweepItemID = uuid.Nil
		},
		"no wallet meta": func(id *evmsweep.SourceSignerIdentity) {
			id.WalletMetaID = uuid.Nil
		},
		"a hardened wallet index": func(id *evmsweep.SourceSignerIdentity) {
			id.WalletIndex = firstHardenedBIP32Index
		},
	} {
		identity := fixture.identity
		mutate(&identity)
		if _, err := fixture.resolver.ResolveTronSourceSigner(
			t.Context(), identity,
		); !errors.Is(err, evmsweep.ErrSourceSignerMismatch) {
			t.Fatalf("%s resolved to %v, want ErrSourceSignerMismatch", name, err)
		}
	}
}

// TestTronTreasuryRoleMustBeIndexZero pins the one role-specific rule.
//
// The treasury is the wallet_meta main wallet, which is index 0 by construction.
// A treasury identity at any other index would derive a key that is not the
// treasury's, and a gas top-up signed with it would spend a customer's wallet to
// fund another customer's wallet.
func TestTronTreasuryRoleMustBeIndexZero(t *testing.T) {
	fixture := newTronSweepResolverFixture(t)

	treasuryAtSeven := fixture.identity
	treasuryAtSeven.Role = evmsweep.SignerRoleTreasury
	if _, err := fixture.resolver.ResolveTronSourceSigner(
		t.Context(), treasuryAtSeven,
	); !errors.Is(err, evmsweep.ErrSourceSignerMismatch) {
		t.Fatalf("a treasury identity at index 7 resolved to %v", err)
	}
}

// TestTronKeyReferenceIsAuditableAndSecretFree checks the recorded evidence.
//
// The reference must say WHICH key signed without revealing it, must pass
// evmsweep's own validator (which requires the whole string lowercase), and must
// distinguish a treasury signature from a deposit-wallet one — otherwise an audit
// of a gas top-up cannot tell whose key paid.
func TestTronKeyReferenceIsAuditableAndSecretFree(t *testing.T) {
	fixture := newTronSweepResolverFixture(t)

	resolved, err := fixture.resolver.ResolveTronSourceSigner(
		t.Context(), fixture.identity,
	)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	reference := resolved.SignerKeyReference()
	if reference != strings.ToLower(reference) {
		t.Fatalf("the key reference is not lowercase: %q", reference)
	}
	if !strings.HasPrefix(reference, "local://"+tronSweepSignerKeyReferenceLabel+"/") {
		t.Fatalf("the key reference does not name the source role: %q", reference)
	}
	// It must carry the identity, so two wallets never share a reference.
	for _, required := range []string{
		fixture.identity.BlockchainID.String(),
		fixture.identity.ProjectID.String(),
		fixture.identity.WalletID.String(),
	} {
		if !strings.Contains(reference, required) {
			t.Fatalf("the key reference omits %s: %q", required, reference)
		}
	}
	// And it must NOT contain the address or anything key-derived. The address is
	// base58check and mixed-case, so its presence would also break the lowercase
	// rule — but the reason to exclude it is that a reference is evidence, not a
	// second copy of the thing it identifies.
	if strings.Contains(reference, fixture.identity.SourceAddress) {
		t.Fatalf("the key reference leaks the address: %q", reference)
	}
	if resolved.SignerKeyVersion() != tronSweepSignerKeyVersion {
		t.Fatalf("key version = %q, want %q",
			resolved.SignerKeyVersion(), tronSweepSignerKeyVersion)
	}

	// The treasury role must produce a distinguishable reference.
	treasury := fixture.identity
	treasury.Role = evmsweep.SignerRoleTreasury
	treasury.WalletIndex = 0
	key, err := keywallet.NewBIP44KeyGenerator(evmSweepResolverTestMnemonic, "").
		CreatePrivateKey(tronSweepCoinType, 0, 0, 0)
	if err != nil {
		t.Fatalf("derive the treasury key: %v", err)
	}
	signer, err := tronoutbound.NewKeySigner(key)
	if err != nil {
		t.Fatalf("derive the treasury address: %v", err)
	}
	treasury.SourceAddress = signer.Address()
	resolvedTreasury, err := fixture.resolver.ResolveTronSourceSigner(
		t.Context(), treasury,
	)
	if err != nil {
		t.Fatalf("resolve the treasury signer: %v", err)
	}
	if !strings.HasPrefix(
		resolvedTreasury.SignerKeyReference(),
		"local://"+tronSweepTreasuryKeyReferenceLabel+"/",
	) {
		t.Fatalf("the treasury reference is not distinguishable: %q",
			resolvedTreasury.SignerKeyReference())
	}
}

// TestTronResolverRefusesMissingDependencies covers construction.
func TestTronResolverRefusesMissingDependencies(t *testing.T) {
	generator := keywallet.NewBIP44KeyGenerator(evmSweepResolverTestMnemonic, "")
	if _, err := NewTronSweepSourceSignerResolver(uuid.Nil, generator); err == nil {
		t.Fatal("a nil blockchain id was accepted")
	}
	if _, err := NewTronSweepSourceSignerResolver(uuid.New(), nil); err == nil {
		t.Fatal("a nil key generator was accepted")
	}
	// A typed-nil generator passes an == nil check and then panics on first use,
	// which is why the constructor screens through nilEVMSweepResolverDependency.
	var absent keywallet.KeyGenerator
	if _, err := NewTronSweepSourceSignerResolver(uuid.New(), absent); err == nil {
		t.Fatal("a typed-nil key generator was accepted")
	}
}

// TestResolvedTronSignerRefusesBadEvidence covers the boundary type directly.
func TestResolvedTronSignerRefusesBadEvidence(t *testing.T) {
	generator := keywallet.NewBIP44KeyGenerator(evmSweepResolverTestMnemonic, "")
	key, err := generator.CreatePrivateKey(tronSweepCoinType, 0, 0, 3)
	if err != nil {
		t.Fatalf("derive a key: %v", err)
	}
	signer, err := tronoutbound.NewKeySigner(key)
	if err != nil {
		t.Fatalf("build a signer: %v", err)
	}

	const goodReference = "local://tron-sweep-source/a/b"
	if _, err := evmsweep.NewResolvedTronSourceSigner(
		signer, goodReference, tronSweepSignerKeyVersion,
	); err != nil {
		t.Fatalf("a valid resolved signer was refused: %v", err)
	}
	for name, reference := range map[string]string{
		"empty":       "",
		"no scheme":   "tron-sweep-source/a/b",
		"bad scheme":  "file://tron-sweep-source/a/b",
		"uppercase":   "local://TRON-SWEEP-SOURCE/a/b",
		"one segment": "local://only",
	} {
		if _, err := evmsweep.NewResolvedTronSourceSigner(
			signer, reference, tronSweepSignerKeyVersion,
		); err == nil {
			t.Fatalf("%s reference (%q) was accepted", name, reference)
		}
	}
	if _, err := evmsweep.NewResolvedTronSourceSigner(
		signer, goodReference, "",
	); err == nil {
		t.Fatal("an empty key version was accepted")
	}
	if _, err := evmsweep.NewResolvedTronSourceSigner(
		nil, goodReference, tronSweepSignerKeyVersion,
	); err == nil {
		t.Fatal("a nil signer was accepted")
	}
}
