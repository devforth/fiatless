package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"fiatless/internal/evmoutbound"
	"fiatless/internal/solanaoutbound"
	"fiatless/internal/tronoutbound"
	"fiatless/internal/xrploutbound"
	ethwallet "fiatless/pkg/blockchains/ethereum/utils/wallet"
	solanawallet "fiatless/pkg/blockchains/solana/wallet"
	tronwallet "fiatless/pkg/blockchains/tron/wallet"
	xrplwallet "fiatless/pkg/blockchains/xrpl/wallet"
	keywallet "fiatless/pkg/wallet"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
)

const (
	resolverTestMnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	resolverTestChainID  = int64(11_155_111)
)

type evmResolverFixture struct {
	resolver SourceSignerResolver
	manager  *resolverTestManager
	identity SourceSignerIdentity
	wallet   *ethwallet.EthereumWallet
}

// The identity that legitimately matches index 17; each refusal below changes one field of it.
func newEVMResolverFixture(t *testing.T) evmResolverFixture {
	t.Helper()
	generator := keywallet.NewBIP44KeyGenerator(resolverTestMnemonic, "")
	private, err := generator.CreatePrivateKey(60, 0, 0, 17)
	if err != nil {
		t.Fatal(err)
	}
	wallet := ethwallet.NewEthereumWallet(private)
	manager := &resolverTestManager{blockchainID: uuid.New(), wallet: wallet}
	keys, err := evmoutbound.NewDepositKeys(manager, generator, 60)
	if err != nil {
		t.Fatal(err)
	}
	resolver, err := NewSourceSignerResolver(keys, resolverTestChainID)
	if err != nil {
		t.Fatal(err)
	}
	return evmResolverFixture{resolver: resolver, manager: manager, wallet: wallet, identity: SourceSignerIdentity{
		Role: SignerRoleDepositWallet, BlockchainID: manager.blockchainID,
		EVMSweepItemID: uuid.New(), DepositWalletID: uuid.New(), WalletID: uuid.New(), WalletMetaID: uuid.New(),
		EIP155ChainID: resolverTestChainID, CoinType: 60, WalletIndex: 17,
		DerivationPath: "m/44'/60'/0'/0/17", SourceAddress: strings.ToLower(wallet.GetAddress().Hex()),
	}}
}

func TestTheEVMSweepResolverKeepsItsKeyEvidence(t *testing.T) {
	t.Parallel()
	f := newEVMResolverFixture(t)
	resolved, err := f.resolver.ResolveSourceSigner(t.Context(), f.identity)
	if err != nil {
		t.Fatalf("ResolveSourceSigner() error = %v", err)
	}
	if !validResolvedSourceSigner(resolved, f.identity.SourceAddress) {
		t.Fatal("the resolved signer does not hold the identity's address")
	}
	want := fmt.Sprintf("local://evm-deposit-wallet-v1/%s/%d/%s/%s/%s/60/17", f.identity.BlockchainID,
		f.identity.EIP155ChainID, f.identity.DepositWalletID, f.identity.WalletMetaID, f.identity.WalletID)
	if resolved.SignerKeyReference() != want || resolved.SignerKeyVersion() != "evm-address-v1" {
		t.Fatalf("signer evidence = %q/%q, want %q/evm-address-v1",
			resolved.SignerKeyReference(), resolved.SignerKeyVersion(), want)
	}
	for _, evidence := range []string{resolved.SignerKeyReference(), resolved.SignerKeyVersion()} {
		if strings.Contains(evidence, resolverTestMnemonic) || strings.Contains(evidence, f.identity.DerivationPath) ||
			strings.Contains(evidence, f.identity.SourceAddress) || len(evidence) > 255 {
			t.Fatalf("signer evidence is not bounded and secret-free: %q", evidence)
		}
	}
}

func TestTheEVMSweepResolverRefusesADriftedIdentityUnread(t *testing.T) {
	t.Parallel()
	for name, mutate := range map[string]func(*SourceSignerIdentity){
		"no role":             func(id *SourceSignerIdentity) { id.Role = "" },
		"a treasury at 17":    func(id *SourceSignerIdentity) { id.Role = SignerRoleTreasury },
		"another blockchain":  func(id *SourceSignerIdentity) { id.BlockchainID = uuid.New() },
		"no sweep item":       func(id *SourceSignerIdentity) { id.EVMSweepItemID = uuid.Nil },
		"no deposit wallet":   func(id *SourceSignerIdentity) { id.DepositWalletID = uuid.Nil },
		"no wallet":           func(id *SourceSignerIdentity) { id.WalletID = uuid.Nil },
		"no wallet metadata":  func(id *SourceSignerIdentity) { id.WalletMetaID = uuid.Nil },
		"another chain id":    func(id *SourceSignerIdentity) { id.EIP155ChainID++ },
		"another coin type":   func(id *SourceSignerIdentity) { id.CoinType++ },
		"a checksum source":   func(id *SourceSignerIdentity) { id.SourceAddress = common.HexToAddress(id.SourceAddress).Hex() },
		"the zero source":     func(id *SourceSignerIdentity) { id.SourceAddress = EIP155Profile.BurnAddress },
		"a malformed source":  func(id *SourceSignerIdentity) { id.SourceAddress = "0x1234" },
		"another coin's path": func(id *SourceSignerIdentity) { id.DerivationPath = "m/44'/61'/0'/0/17" },
		"another index path":  func(id *SourceSignerIdentity) { id.DerivationPath = "m/44'/60'/0'/0/18" },
		"a hardened index": func(id *SourceSignerIdentity) {
			id.WalletIndex = firstHardenedSweepBIP32Index
			id.DerivationPath = "m/44'/60'/0'/0/2147483648"
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newEVMResolverFixture(t)
			mutate(&f.identity)
			if _, err := f.resolver.ResolveSourceSigner(t.Context(), f.identity); !errors.Is(err, ErrInvalidSourceSignerIdentity) {
				t.Fatalf("ResolveSourceSigner() error = %v, want ErrInvalidSourceSignerIdentity", err)
			}
			if f.manager.walletCalls != 0 {
				t.Fatalf("GetWallet() calls = %d, want 0", f.manager.walletCalls)
			}
		})
	}
	f := newEVMResolverFixture(t)
	if _, err := f.resolver.ResolveSourceSigner(nil, f.identity); !errors.Is(err, ErrInvalidSourceSignerIdentity) ||
		f.manager.walletCalls != 0 {
		t.Fatalf("no context: ResolveSourceSigner() error/calls = %v/%d", err, f.manager.walletCalls)
	}
}

func TestTheEVMSweepResolverAnswersAKeyRefusalAsAMismatch(t *testing.T) {
	t.Parallel()
	const managerSecret = "manager-provider-secret"
	f := newEVMResolverFixture(t)
	f.manager.getWalletErr = errors.New(managerSecret)
	_, err := f.resolver.ResolveSourceSigner(t.Context(), f.identity)
	if !errors.Is(err, ErrSourceSignerMismatch) || strings.Contains(err.Error(), managerSecret) {
		t.Fatalf("ResolveSourceSigner() error = %v, want ErrSourceSignerMismatch", err)
	}

	f = newEVMResolverFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	f.manager.onWalletLookup = cancel
	if _, err := f.resolver.ResolveSourceSigner(ctx, f.identity); !errors.Is(err, context.Canceled) ||
		f.manager.walletCalls != 1 {
		t.Fatalf("a cancelled lookup: ResolveSourceSigner() error/calls = %v/%d", err, f.manager.walletCalls)
	}

	keys, err := evmoutbound.NewDepositKeys(
		&resolverTestManager{blockchainID: uuid.New()}, keywallet.NewBIP44KeyGenerator(resolverTestMnemonic, ""), 60)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewSourceSignerResolver(keys, 0); err == nil {
		t.Fatal("a zero EIP-155 chain id was accepted")
	}
	if _, err := NewSourceSignerResolver(nil, resolverTestChainID); err == nil {
		t.Fatal("no deposit keys were accepted")
	}
}

type tronResolverFixture struct {
	resolver TronSourceSignerResolver
	identity SourceSignerIdentity
}

// The identity that legitimately matches index 7; each refusal below changes exactly one field.
func newTronResolverFixture(t *testing.T) tronResolverFixture {
	t.Helper()
	generator := keywallet.NewBIP44KeyGenerator(resolverTestMnemonic, "")
	keys, err := tronoutbound.NewDepositKeys(generator)
	if err != nil {
		t.Fatal(err)
	}
	blockchainID := uuid.New()
	resolver, err := NewTronSourceSignerResolver(blockchainID, keys)
	if err != nil {
		t.Fatal(err)
	}
	return tronResolverFixture{resolver: resolver, identity: SourceSignerIdentity{
		Role: SignerRoleDepositWallet, BlockchainID: blockchainID,
		EVMSweepItemID: uuid.New(), DepositWalletID: uuid.New(), WalletID: uuid.New(), WalletMetaID: uuid.New(),
		CoinType: 195, WalletIndex: 7, DerivationPath: "m/44'/195'/0'/0/7",
		SourceAddress: tronResolverAddress(t, generator, 7),
	}}
}

func tronResolverAddress(t *testing.T, generator *keywallet.BIPKeyGenerator, index uint32) string {
	t.Helper()
	private, err := generator.CreatePrivateKey(195, 0, 0, index)
	if err != nil {
		t.Fatal(err)
	}
	return tronwallet.NewTronWallet(private).GetAddress().String()
}

func TestTheTronSweepResolverProvesTheKeyOwnsTheRecordedAddress(t *testing.T) {
	t.Parallel()
	f := newTronResolverFixture(t)
	resolved, err := f.resolver.ResolveTronSourceSigner(t.Context(), f.identity)
	if err != nil {
		t.Fatalf("a matching identity was refused: %v", err)
	}
	if resolved.Address() != f.identity.SourceAddress {
		t.Fatalf("resolved address = %q, want %q", resolved.Address(), f.identity.SourceAddress)
	}

	mismatched := f.identity
	mismatched.SourceAddress = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
	if _, err := f.resolver.ResolveTronSourceSigner(t.Context(), mismatched); !errors.Is(err, ErrSourceSignerMismatch) {
		t.Fatalf("a foreign address resolved to %v, want ErrSourceSignerMismatch", err)
	}
	movedIndex := f.identity
	movedIndex.WalletIndex++
	if _, err := f.resolver.ResolveTronSourceSigner(t.Context(), movedIndex); !errors.Is(err, ErrSourceSignerMismatch) {
		t.Fatalf("a moved wallet index resolved to %v, want ErrSourceSignerMismatch", err)
	}
}

func TestTheTronSweepResolverRefusesAnAccountModelIdentity(t *testing.T) {
	t.Parallel()
	f := newTronResolverFixture(t)
	for name, mutate := range map[string]func(*SourceSignerIdentity){
		"an EIP-155 chain id":     func(id *SourceSignerIdentity) { id.EIP155ChainID = 56 },
		"the EVM coin type":       func(id *SourceSignerIdentity) { id.CoinType = 60 },
		"a foreign blockchain":    func(id *SourceSignerIdentity) { id.BlockchainID = uuid.New() },
		"no derivation path":      func(id *SourceSignerIdentity) { id.DerivationPath = "" },
		"no source address":       func(id *SourceSignerIdentity) { id.SourceAddress = "" },
		"no item":                 func(id *SourceSignerIdentity) { id.EVMSweepItemID = uuid.Nil },
		"no wallet meta":          func(id *SourceSignerIdentity) { id.WalletMetaID = uuid.Nil },
		"a hardened wallet index": func(id *SourceSignerIdentity) { id.WalletIndex = firstHardenedSweepBIP32Index },
		"a treasury at index 7":   func(id *SourceSignerIdentity) { id.Role = SignerRoleTreasury },
	} {
		identity := f.identity
		mutate(&identity)
		if _, err := f.resolver.ResolveTronSourceSigner(t.Context(), identity); !errors.Is(err, ErrSourceSignerMismatch) {
			t.Fatalf("%s resolved to %v, want ErrSourceSignerMismatch", name, err)
		}
	}
	if _, err := f.resolver.ResolveTronSourceSigner(nil, f.identity); err == nil {
		t.Fatal("no context was accepted")
	}
	keys, err := tronoutbound.NewDepositKeys(keywallet.NewBIP44KeyGenerator(resolverTestMnemonic, ""))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewTronSourceSignerResolver(uuid.Nil, keys); err == nil {
		t.Fatal("a nil blockchain id was accepted")
	}
	if _, err := NewTronSourceSignerResolver(uuid.New(), nil); err == nil {
		t.Fatal("no deposit keys were accepted")
	}
}

func TestTheTronSweepKeyReferenceIsAuditableAndSecretFree(t *testing.T) {
	t.Parallel()
	f := newTronResolverFixture(t)
	resolved, err := f.resolver.ResolveTronSourceSigner(t.Context(), f.identity)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	want := fmt.Sprintf("local://tron-sweep-source/%s/%s/%s/%s/195/7", f.identity.BlockchainID,
		f.identity.DepositWalletID, f.identity.WalletMetaID, f.identity.WalletID)
	if resolved.SignerKeyReference() != want || resolved.SignerKeyVersion() != "tron-address-v1" {
		t.Fatalf("signer evidence = %q/%q, want %q/tron-address-v1",
			resolved.SignerKeyReference(), resolved.SignerKeyVersion(), want)
	}

	treasury := f.identity
	treasury.Role, treasury.WalletIndex, treasury.DerivationPath = SignerRoleTreasury, 0, "m/44'/195'/0'/0/0"
	treasury.SourceAddress = tronResolverAddress(t, keywallet.NewBIP44KeyGenerator(resolverTestMnemonic, ""), 0)
	resolvedTreasury, err := f.resolver.ResolveTronSourceSigner(t.Context(), treasury)
	if err != nil {
		t.Fatalf("resolve the treasury signer: %v", err)
	}
	if !strings.HasPrefix(resolvedTreasury.SignerKeyReference(), "local://tron-sweep-treasury/") {
		t.Fatalf("the treasury reference is not distinguishable: %q", resolvedTreasury.SignerKeyReference())
	}
}

func TestAResolvedTronSignerRefusesBadEvidence(t *testing.T) {
	t.Parallel()
	private, err := keywallet.NewBIP44KeyGenerator(resolverTestMnemonic, "").CreatePrivateKey(195, 0, 0, 3)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := tronoutbound.NewKeySigner(private)
	if err != nil {
		t.Fatal(err)
	}
	const goodReference = "local://tron-sweep-source/a/b"
	if _, err := NewResolvedTronSourceSigner(signer, goodReference, tronSweepSignerKeyVersion); err != nil {
		t.Fatalf("a valid resolved signer was refused: %v", err)
	}
	for name, reference := range map[string]string{
		"empty": "", "no scheme": "tron-sweep-source/a/b", "bad scheme": "file://tron-sweep-source/a/b",
		"uppercase": "local://TRON-SWEEP-SOURCE/a/b", "one segment": "local://only",
	} {
		if _, err := NewResolvedTronSourceSigner(signer, reference, tronSweepSignerKeyVersion); !errors.Is(err, ErrSourceSignerMismatch) {
			t.Fatalf("%s reference (%q): %v, want ErrSourceSignerMismatch", name, reference, err)
		}
	}
	if _, err := NewResolvedTronSourceSigner(signer, goodReference, ""); !errors.Is(err, ErrSourceSignerMismatch) {
		t.Fatalf("an empty key version: %v, want ErrSourceSignerMismatch", err)
	}
	if _, err := NewResolvedTronSourceSigner(nil, goodReference, tronSweepSignerKeyVersion); !errors.Is(err, ErrSourceSignerMismatch) {
		t.Fatalf("a nil signer: %v, want ErrSourceSignerMismatch", err)
	}
}

// Its identities carry the BIP-44 spelling; the key is derived at the index on SLIP-10's path.
func TestTheSolanaSweepResolverSignsBothRolesAtTheirIndex(t *testing.T) {
	t.Parallel()
	generator := keywallet.NewSLIP10Ed25519KeyGenerator(resolverTestMnemonic, "")
	keys, err := solanaoutbound.NewDepositKeys(generator)
	if err != nil {
		t.Fatal(err)
	}
	blockchainID := uuid.New()
	resolver, err := NewSolanaSourceSignerResolver(blockchainID, keys)
	if err != nil {
		t.Fatal(err)
	}
	address := func(index uint32) string {
		private, err := generator.CreateEd25519PrivateKey(501, 0, 0, index)
		if err != nil {
			t.Fatal(err)
		}
		return solanawallet.NewSolanaWallet(&private).GetAddress().String()
	}
	identity := SourceSignerIdentity{
		Role: SignerRoleDepositWallet, BlockchainID: blockchainID,
		EVMSweepItemID: uuid.New(), DepositWalletID: uuid.New(), WalletID: uuid.New(), WalletMetaID: uuid.New(),
		CoinType: 501, WalletIndex: 7, DerivationPath: "m/44'/501'/0'/0/7", SourceAddress: address(7),
	}
	for role, index := range map[SignerRole]uint32{SignerRoleDepositWallet: 7, SignerRoleTreasury: 0} {
		signing := identity
		signing.Role, signing.WalletIndex, signing.SourceAddress = role, index, address(index)
		signing.DerivationPath = fmt.Sprintf("m/44'/501'/0'/0/%d", index)
		resolved, err := resolver.ResolveSolanaSourceSigner(t.Context(), signing)
		if err != nil {
			t.Fatalf("%s at index %d was refused: %v", role, index, err)
		}
		label := map[SignerRole]string{SignerRoleDepositWallet: "solana-sweep-source", SignerRoleTreasury: "solana-sweep-treasury"}[role]
		want := fmt.Sprintf("local://%s/%s/%s/%s/%s/501/%d", label, blockchainID,
			signing.DepositWalletID, signing.WalletMetaID, signing.WalletID, index)
		if resolved.Address() != signing.SourceAddress || resolved.SignerKeyReference() != want ||
			resolved.SignerKeyVersion() != "solana-address-v1" {
			t.Fatalf("%s resolved %s named %q/%q", role, resolved.Address(),
				resolved.SignerKeyReference(), resolved.SignerKeyVersion())
		}
	}

	for name, mutate := range map[string]func(*SourceSignerIdentity){
		"another index's address": func(id *SourceSignerIdentity) { id.SourceAddress = address(8) },
		"a treasury at index 7":   func(id *SourceSignerIdentity) { id.Role = SignerRoleTreasury },
		"the Tron coin type":      func(id *SourceSignerIdentity) { id.CoinType = 195 },
		"a foreign blockchain":    func(id *SourceSignerIdentity) { id.BlockchainID = uuid.New() },
	} {
		refused := identity
		mutate(&refused)
		if _, err := resolver.ResolveSolanaSourceSigner(t.Context(), refused); !errors.Is(err, ErrSourceSignerMismatch) {
			t.Fatalf("%s resolved to %v, want ErrSourceSignerMismatch", name, err)
		}
	}
}

func TestTheXRPLSweepResolverServesOnlyTheDepositWallet(t *testing.T) {
	t.Parallel()
	generator := keywallet.NewBIP44KeyGenerator(resolverTestMnemonic, "")
	keys, err := xrploutbound.NewDepositKeys(generator)
	if err != nil {
		t.Fatal(err)
	}
	blockchainID := uuid.New()
	resolver, err := NewXRPLSourceSignerResolver(blockchainID, keys)
	if err != nil {
		t.Fatal(err)
	}
	address := func(index uint32) string {
		bip32Key, err := generator.CreateBIP32Key(144, 0, 0, index)
		if err != nil {
			t.Fatal(err)
		}
		return xrplwallet.NewXRPLWallet(bip32Key).GetAddress().String()
	}
	identity := SourceSignerIdentity{
		Role: SignerRoleDepositWallet, BlockchainID: blockchainID,
		EVMSweepItemID: uuid.New(), DepositWalletID: uuid.New(), WalletID: uuid.New(), WalletMetaID: uuid.New(),
		CoinType: 144, WalletIndex: 7, DerivationPath: "m/44'/144'/0'/0/7", SourceAddress: address(7),
	}
	resolved, err := resolver.ResolveXRPLSourceSigner(t.Context(), identity)
	if err != nil {
		t.Fatalf("a matching identity was refused: %v", err)
	}
	want := fmt.Sprintf("local://xrpl-sweep-source/%s/%s/%s/%s/144/7", blockchainID,
		identity.DepositWalletID, identity.WalletMetaID, identity.WalletID)
	if resolved.Address() != identity.SourceAddress || resolved.SignerKeyReference() != want ||
		resolved.SignerKeyVersion() != "xrpl-address-v1" {
		t.Fatalf("resolved %s named %q/%q", resolved.Address(), resolved.SignerKeyReference(), resolved.SignerKeyVersion())
	}

	treasury := identity
	treasury.Role, treasury.WalletIndex, treasury.DerivationPath, treasury.SourceAddress =
		SignerRoleTreasury, 0, "m/44'/144'/0'/0/0", address(0)
	for name, refused := range map[string]SourceSignerIdentity{
		"the treasury":            treasury,
		"another index's address": func() SourceSignerIdentity { id := identity; id.SourceAddress = address(8); return id }(),
		"a moved index":           func() SourceSignerIdentity { id := identity; id.WalletIndex = 8; return id }(),
		"an EIP-155 chain id":     func() SourceSignerIdentity { id := identity; id.EIP155ChainID = 1; return id }(),
	} {
		if _, err := resolver.ResolveXRPLSourceSigner(t.Context(), refused); !errors.Is(err, ErrSourceSignerMismatch) {
			t.Fatalf("%s resolved to %v, want ErrSourceSignerMismatch", name, err)
		}
	}
	if _, err := NewXRPLSourceSignerResolver(uuid.Nil, keys); err == nil {
		t.Fatal("a nil blockchain id was accepted")
	}
}

type resolverTestManager struct {
	blockchainID   uuid.UUID
	wallet         *ethwallet.EthereumWallet
	getWalletErr   error
	onWalletLookup func()
	walletCalls    int
}

func (manager *resolverTestManager) GetWallet(string) (*ethwallet.EthereumWallet, error) {
	manager.walletCalls++
	if manager.onWalletLookup != nil {
		manager.onWalletLookup()
	}
	return manager.wallet, manager.getWalletErr
}

func (manager *resolverTestManager) GetBlockchainID() uuid.UUID { return manager.blockchainID }

func (*resolverTestManager) GetMainWallet() (*ethwallet.EthereumWallet, error) {
	panic("unexpected GetMainWallet call")
}
