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

// The identity that legitimately matches index 7; each rejection below changes exactly one field.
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
			BlockchainID:    blockchainID,
			EVMSweepItemID:  uuid.New(),
			DepositWalletID: uuid.New(),
			WalletID:        uuid.New(),
			WalletMetaID:    uuid.New(),
			EIP155ChainID:   0,
			CoinType:        tronSweepCoinType,
			WalletIndex:     walletIndex,
			DerivationPath:  "m/44'/195'/0'/0/7",
			SourceAddress:   signer.Address(),
		},
	}
}

func TestTronResolverProvesTheKeyOwnsTheRecordedAddress(t *testing.T) {
	t.Parallel()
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

	mismatched := fixture.identity
	mismatched.SourceAddress = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
	if _, err := fixture.resolver.ResolveTronSourceSigner(
		t.Context(), mismatched,
	); !errors.Is(err, evmsweep.ErrSourceSignerMismatch) {
		t.Fatalf("a foreign address resolved to %v, want ErrSourceSignerMismatch", err)
	}

	movedIndex := fixture.identity
	movedIndex.WalletIndex = fixture.identity.WalletIndex + 1
	if _, err := fixture.resolver.ResolveTronSourceSigner(
		t.Context(), movedIndex,
	); !errors.Is(err, evmsweep.ErrSourceSignerMismatch) {
		t.Fatalf("a moved wallet index resolved to %v, want ErrSourceSignerMismatch", err)
	}
}

func TestTronResolverRefusesAnAccountModelIdentity(t *testing.T) {
	t.Parallel()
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

func TestTronTreasuryRoleMustBeIndexZero(t *testing.T) {
	t.Parallel()
	fixture := newTronSweepResolverFixture(t)

	treasuryAtSeven := fixture.identity
	treasuryAtSeven.Role = evmsweep.SignerRoleTreasury
	if _, err := fixture.resolver.ResolveTronSourceSigner(
		t.Context(), treasuryAtSeven,
	); !errors.Is(err, evmsweep.ErrSourceSignerMismatch) {
		t.Fatalf("a treasury identity at index 7 resolved to %v", err)
	}
}

func TestTronKeyReferenceIsAuditableAndSecretFree(t *testing.T) {
	t.Parallel()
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
	for _, required := range []string{
		fixture.identity.BlockchainID.String(),
		fixture.identity.WalletID.String(),
	} {
		if !strings.Contains(reference, required) {
			t.Fatalf("the key reference omits %s: %q", required, reference)
		}
	}
	if strings.Contains(reference, fixture.identity.SourceAddress) {
		t.Fatalf("the key reference leaks the address: %q", reference)
	}
	if resolved.SignerKeyVersion() != tronSweepSignerKeyVersion {
		t.Fatalf("key version = %q, want %q",
			resolved.SignerKeyVersion(), tronSweepSignerKeyVersion)
	}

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

func TestTronResolverRefusesMissingDependencies(t *testing.T) {
	t.Parallel()
	generator := keywallet.NewBIP44KeyGenerator(evmSweepResolverTestMnemonic, "")
	if _, err := NewTronSweepSourceSignerResolver(uuid.Nil, generator); err == nil {
		t.Fatal("a nil blockchain id was accepted")
	}
	if _, err := NewTronSweepSourceSignerResolver(uuid.New(), nil); err == nil {
		t.Fatal("a nil key generator was accepted")
	}
}

func TestResolvedTronSignerRefusesBadEvidence(t *testing.T) {
	t.Parallel()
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
