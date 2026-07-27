package chains

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"fiatless/internal/constants"
	"fiatless/internal/evmsweep"
	internalmodels "fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
	evmwalletmanager "fiatless/internal/wallets/evm"
	"fiatless/pkg/blockchains/ethereum"
	ethmodels "fiatless/pkg/blockchains/ethereum/models"
	ethaddress "fiatless/pkg/blockchains/ethereum/utils/address"
	ethwallet "fiatless/pkg/blockchains/ethereum/utils/wallet"
	keywallet "fiatless/pkg/wallet"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
)

const (
	evmSweepResolverTestMnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	evmSweepResolverChainID      = int64(11_155_111)
)

func TestRegistryEVMSweepSourceSignerResolver(t *testing.T) {
	generator := keywallet.NewBIP44KeyGenerator(evmSweepResolverTestMnemonic, "")
	signer := evmSweepResolverDerivedWallet(t, generator, 60, 17)
	blockchainID := uuid.New()
	manager := &evmSweepResolverManager{
		blockchainID: blockchainID,
		wallet:       signer,
	}
	resolver, err := newRegistryEVMSweepSourceSignerResolver(
		manager, generator, evmSweepResolverChainID, 60,
	)
	if err != nil {
		t.Fatalf("newRegistryEVMSweepSourceSignerResolver() error = %v", err)
	}
	identity := evmSweepResolverIdentity(blockchainID, signer, 60, 17)

	resolved, err := resolver.ResolveSourceSigner(context.Background(), identity)
	if err != nil {
		t.Fatalf("ResolveSourceSigner() error = %v", err)
	}
	if manager.walletLookup != signer.GetAddress().Hex() ||
		manager.walletLookup == identity.SourceAddress {
		t.Fatalf(
			"GetWallet() lookup = %q, source = %q",
			manager.walletLookup,
			identity.SourceAddress,
		)
	}
	wantReference := fmt.Sprintf(
		"local://%s/%s/%d/%s/%s/%s/%s/60/17",
		evmSweepSignerKeyReferenceLabel,
		identity.BlockchainID,
		identity.EIP155ChainID,
		identity.ProjectID,
		identity.DepositWalletID,
		identity.WalletMetaID,
		identity.WalletID,
	)
	wantVersion := evmSweepSignerKeyVersion
	if resolved.SignerKeyReference() != wantReference ||
		resolved.SignerKeyVersion() != wantVersion {
		t.Fatalf(
			"signer evidence = %q/%q, want %q/%q",
			resolved.SignerKeyReference(),
			resolved.SignerKeyVersion(),
			wantReference,
			wantVersion,
		)
	}
	for _, evidence := range []string{
		resolved.SignerKeyReference(),
		resolved.SignerKeyVersion(),
	} {
		if strings.Contains(evidence, evmSweepResolverTestMnemonic) ||
			strings.Contains(evidence, identity.DerivationPath) ||
			strings.Contains(evidence, identity.SourceAddress) ||
			len(evidence) > 255 {
			t.Fatalf("signer evidence is not bounded and secret-free: %q", evidence)
		}
	}
}

func TestRegistryEVMSweepSourceSignerResolverRejectsIdentityDrift(t *testing.T) {
	generator := keywallet.NewBIP44KeyGenerator(evmSweepResolverTestMnemonic, "")
	signer := evmSweepResolverDerivedWallet(t, generator, 60, 17)
	blockchainID := uuid.New()

	tests := []struct {
		name   string
		mutate func(*evmsweep.SourceSignerIdentity)
	}{
		{name: "project ID", mutate: func(value *evmsweep.SourceSignerIdentity) {
			value.ProjectID = uuid.Nil
		}},
		{name: "blockchain ID", mutate: func(value *evmsweep.SourceSignerIdentity) {
			value.BlockchainID = uuid.New()
		}},
		{name: "sweep item ID", mutate: func(value *evmsweep.SourceSignerIdentity) {
			value.EVMSweepItemID = uuid.Nil
		}},
		{name: "deposit wallet ID", mutate: func(value *evmsweep.SourceSignerIdentity) {
			value.DepositWalletID = uuid.Nil
		}},
		{name: "wallet ID", mutate: func(value *evmsweep.SourceSignerIdentity) {
			value.WalletID = uuid.Nil
		}},
		{name: "wallet metadata ID", mutate: func(value *evmsweep.SourceSignerIdentity) {
			value.WalletMetaID = uuid.Nil
		}},
		{name: "EIP-155 chain ID", mutate: func(value *evmsweep.SourceSignerIdentity) {
			value.EIP155ChainID++
		}},
		{name: "coin type", mutate: func(value *evmsweep.SourceSignerIdentity) {
			value.CoinType++
		}},
		{name: "checksum source", mutate: func(value *evmsweep.SourceSignerIdentity) {
			value.SourceAddress = signer.GetAddress().Hex()
		}},
		{name: "zero source", mutate: func(value *evmsweep.SourceSignerIdentity) {
			value.SourceAddress = "0x0000000000000000000000000000000000000000"
		}},
		{name: "malformed source", mutate: func(value *evmsweep.SourceSignerIdentity) {
			value.SourceAddress = "0x1234"
		}},
		{name: "coin path", mutate: func(value *evmsweep.SourceSignerIdentity) {
			value.DerivationPath = "m/44'/61'/0'/0/17"
		}},
		{name: "index path", mutate: func(value *evmsweep.SourceSignerIdentity) {
			value.DerivationPath = "m/44'/60'/0'/0/18"
		}},
		{name: "hardened index", mutate: func(value *evmsweep.SourceSignerIdentity) {
			value.WalletIndex = firstHardenedBIP32Index
			value.DerivationPath = "m/44'/60'/0'/0/2147483648"
		}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			manager := &evmSweepResolverManager{
				blockchainID: blockchainID,
				wallet:       signer,
			}
			resolver, err := newRegistryEVMSweepSourceSignerResolver(
				manager, generator, evmSweepResolverChainID, 60,
			)
			if err != nil {
				t.Fatal(err)
			}
			identity := evmSweepResolverIdentity(blockchainID, signer, 60, 17)
			test.mutate(&identity)

			_, err = resolver.ResolveSourceSigner(context.Background(), identity)
			if !errors.Is(err, evmsweep.ErrInvalidSourceSignerIdentity) {
				t.Fatalf("ResolveSourceSigner() error = %v", err)
			}
			if manager.walletCalls != 0 {
				t.Fatalf("GetWallet() calls = %d, want 0", manager.walletCalls)
			}
		})
	}
}

func TestRegistryEVMSweepSourceSignerResolverRejectsManagerMismatch(t *testing.T) {
	const managerSecret = "manager-provider-secret"
	generator := keywallet.NewBIP44KeyGenerator(evmSweepResolverTestMnemonic, "")
	signer := evmSweepResolverDerivedWallet(t, generator, 60, 17)
	otherSigner := evmSweepResolverWallet(t, strings.Repeat("5", 64))
	blockchainID := uuid.New()
	identity := evmSweepResolverIdentity(blockchainID, signer, 60, 17)

	tests := []struct {
		name     string
		wallet   *ethwallet.EthereumWallet
		getErr   error
		onLookup func()
		wantErr  error
	}{
		{
			name:    "manager error",
			getErr:  errors.New(managerSecret),
			wantErr: evmsweep.ErrSourceSignerMismatch,
		},
		{
			name:    "missing wallet",
			wantErr: evmsweep.ErrSourceSignerMismatch,
		},
		{
			name:    "missing private key",
			wallet:  ethwallet.NewEthereumWallet(nil, nil),
			wantErr: evmsweep.ErrSourceSignerMismatch,
		},
		{
			name:    "different derived address",
			wallet:  otherSigner,
			wantErr: evmsweep.ErrSourceSignerMismatch,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			manager := &evmSweepResolverManager{
				blockchainID:   blockchainID,
				wallet:         test.wallet,
				getWalletErr:   test.getErr,
				onWalletLookup: test.onLookup,
			}
			resolver, err := newRegistryEVMSweepSourceSignerResolver(
				manager, generator, evmSweepResolverChainID, 60,
			)
			if err != nil {
				t.Fatal(err)
			}
			_, err = resolver.ResolveSourceSigner(context.Background(), identity)
			if !errors.Is(err, test.wantErr) ||
				strings.Contains(err.Error(), managerSecret) {
				t.Fatalf("ResolveSourceSigner() error = %v", err)
			}
			if manager.walletLookup != signer.GetAddress().Hex() {
				t.Fatalf("GetWallet() lookup = %q", manager.walletLookup)
			}
		})
	}
}

func TestRegistryEVMSweepSourceSignerResolverRejectsDerivationMismatch(t *testing.T) {
	generator := keywallet.NewBIP44KeyGenerator(evmSweepResolverTestMnemonic, "")
	signer := evmSweepResolverDerivedWallet(t, generator, 60, 17)
	blockchainID := uuid.New()
	manager := &evmSweepResolverManager{blockchainID: blockchainID, wallet: signer}

	t.Run("frozen index does not derive source", func(t *testing.T) {
		resolver, err := newRegistryEVMSweepSourceSignerResolver(
			manager, generator, evmSweepResolverChainID, 60,
		)
		if err != nil {
			t.Fatal(err)
		}
		identity := evmSweepResolverIdentity(blockchainID, signer, 60, 18)
		identity.SourceAddress = strings.ToLower(signer.GetAddress().Hex())

		_, err = resolver.ResolveSourceSigner(context.Background(), identity)
		if !errors.Is(err, evmsweep.ErrSourceSignerMismatch) {
			t.Fatalf("ResolveSourceSigner() error = %v", err)
		}
	})

	t.Run("configured derivation namespace differs from manager", func(t *testing.T) {
		otherGenerator := keywallet.NewBIP44KeyGenerator(
			"legal winner thank year wave sausage worth useful legal winner thank yellow",
			"",
		)
		resolver, err := newRegistryEVMSweepSourceSignerResolver(
			manager, otherGenerator, evmSweepResolverChainID, 60,
		)
		if err != nil {
			t.Fatal(err)
		}
		identity := evmSweepResolverIdentity(blockchainID, signer, 60, 17)

		_, err = resolver.ResolveSourceSigner(context.Background(), identity)
		if !errors.Is(err, evmsweep.ErrSourceSignerMismatch) {
			t.Fatalf("ResolveSourceSigner() error = %v", err)
		}
	})

	t.Run("derivation error is redacted", func(t *testing.T) {
		const secret = "derivation-secret-should-not-escape"
		brokenGenerator := keywallet.NewBIP44KeyGenerator(secret, "")
		resolver, err := newRegistryEVMSweepSourceSignerResolver(
			manager, brokenGenerator, evmSweepResolverChainID, 60,
		)
		if err != nil {
			t.Fatal(err)
		}
		identity := evmSweepResolverIdentity(blockchainID, signer, 60, 17)

		_, err = resolver.ResolveSourceSigner(context.Background(), identity)
		if !errors.Is(err, evmsweep.ErrSourceSignerMismatch) ||
			strings.Contains(err.Error(), secret) {
			t.Fatalf("ResolveSourceSigner() error = %v", err)
		}
	})
}

func TestRegistryEVMSweepSourceSignerResolverRejectsManagerIdentityDrift(t *testing.T) {
	generator := keywallet.NewBIP44KeyGenerator(evmSweepResolverTestMnemonic, "")
	signer := evmSweepResolverDerivedWallet(t, generator, 60, 17)
	blockchainID := uuid.New()
	manager := &evmSweepResolverManager{blockchainID: blockchainID, wallet: signer}
	resolver, err := newRegistryEVMSweepSourceSignerResolver(
		manager, generator, evmSweepResolverChainID, 60,
	)
	if err != nil {
		t.Fatal(err)
	}
	identity := evmSweepResolverIdentity(blockchainID, signer, 60, 17)
	manager.blockchainID = uuid.New()

	_, err = resolver.ResolveSourceSigner(context.Background(), identity)
	if !errors.Is(err, evmsweep.ErrInvalidSourceSignerIdentity) ||
		manager.walletCalls != 0 {
		t.Fatalf("ResolveSourceSigner() error/calls = %v/%d", err, manager.walletCalls)
	}
}

func TestRegistryEVMSweepSourceSignerResolverFormattingIsRedacted(t *testing.T) {
	const secret = "resolver-manager-secret-should-not-escape"
	generator := keywallet.NewBIP44KeyGenerator(evmSweepResolverTestMnemonic, "")
	manager := &evmSweepResolverManager{
		blockchainID: uuid.New(),
		formatSecret: secret,
	}
	resolver, err := newRegistryEVMSweepSourceSignerResolver(
		manager, generator, evmSweepResolverChainID, 60,
	)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(resolver)
	if err != nil {
		t.Fatal(err)
	}
	for name, rendered := range map[string]string{
		"percent-v":       fmt.Sprintf("%v", resolver),
		"percent-plus-v":  fmt.Sprintf("%+v", resolver),
		"percent-hash-v":  fmt.Sprintf("%#v", resolver),
		"value-percent-v": fmt.Sprintf("%v", *resolver),
		"JSON":            string(encoded),
	} {
		if strings.Contains(rendered, secret) ||
			strings.Contains(rendered, evmSweepResolverTestMnemonic) {
			t.Fatalf("%s leaked resolver custody state: %s", name, rendered)
		}
	}
}

func TestRegistryEVMSweepSourceSignerResolverWithRealManagerAndDatabase(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	blockchainID := constants.GetEthereumBlockchainID(internalmodels.EthereumTestnetSepolia)
	generator := keywallet.NewBIP44KeyGenerator(evmSweepResolverTestMnemonic, "")
	manager := evmwalletmanager.NewWalletManager(
		generator,
		nil,
		repositories.NewRepositories(db),
		blockchainID,
		60,
	)
	if err := manager.Init(); err != nil {
		t.Fatalf("initialize real EVM wallet manager: %v", err)
	}
	walletID := uuid.New()
	signer, err := manager.CreateWalletWithID(t.Context(), walletID)
	if err != nil {
		t.Fatalf("create real managed wallet: %v", err)
	}
	var record internalmodels.Wallet
	if err := db.Where("id = ?", walletID).Take(&record).Error; err != nil {
		t.Fatalf("load real managed wallet: %v", err)
	}
	identity := evmSweepResolverIdentity(
		blockchainID, signer, 60, record.Index,
	)
	identity.WalletID = record.ID
	identity.WalletMetaID = record.MetaID
	identity.DerivationPath = record.DerivationPath
	resolver, err := newRegistryEVMSweepSourceSignerResolver(
		manager, generator, evmSweepResolverChainID, 60,
	)
	if err != nil {
		t.Fatal(err)
	}

	resolved, err := resolver.ResolveSourceSigner(t.Context(), identity)
	if err != nil {
		t.Fatalf("ResolveSourceSigner() with real manager error = %v", err)
	}
	for _, component := range []string{
		identity.BlockchainID.String(),
		identity.ProjectID.String(),
		identity.DepositWalletID.String(),
		identity.WalletMetaID.String(),
		identity.WalletID.String(),
	} {
		if !strings.Contains(resolved.SignerKeyReference(), component) {
			t.Fatalf(
				"real-manager signer reference %q omits %q",
				resolved.SignerKeyReference(),
				component,
			)
		}
	}
}

func TestRegistryEVMSweepSourceSignerResolverPreservesContextCancellation(t *testing.T) {
	generator := keywallet.NewBIP44KeyGenerator(evmSweepResolverTestMnemonic, "")
	signer := evmSweepResolverDerivedWallet(t, generator, 60, 17)
	blockchainID := uuid.New()
	identity := evmSweepResolverIdentity(blockchainID, signer, 60, 17)

	t.Run("before lookup", func(t *testing.T) {
		manager := &evmSweepResolverManager{blockchainID: blockchainID, wallet: signer}
		resolver, err := newRegistryEVMSweepSourceSignerResolver(
			manager, generator, evmSweepResolverChainID, 60,
		)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = resolver.ResolveSourceSigner(ctx, identity)
		if !errors.Is(err, context.Canceled) || manager.walletCalls != 0 {
			t.Fatalf("ResolveSourceSigner() error/calls = %v/%d", err, manager.walletCalls)
		}
	})

	t.Run("during lookup", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		manager := &evmSweepResolverManager{
			blockchainID:   blockchainID,
			wallet:         signer,
			onWalletLookup: cancel,
		}
		resolver, err := newRegistryEVMSweepSourceSignerResolver(
			manager, generator, evmSweepResolverChainID, 60,
		)
		if err != nil {
			t.Fatal(err)
		}
		_, err = resolver.ResolveSourceSigner(ctx, identity)
		if !errors.Is(err, context.Canceled) || manager.walletCalls != 1 {
			t.Fatalf("ResolveSourceSigner() error/calls = %v/%d", err, manager.walletCalls)
		}
	})

	t.Run("nil context", func(t *testing.T) {
		manager := &evmSweepResolverManager{blockchainID: blockchainID, wallet: signer}
		resolver, err := newRegistryEVMSweepSourceSignerResolver(
			manager, generator, evmSweepResolverChainID, 60,
		)
		if err != nil {
			t.Fatal(err)
		}
		_, err = resolver.ResolveSourceSigner(nil, identity)
		if !errors.Is(err, evmsweep.ErrInvalidSourceSignerIdentity) ||
			manager.walletCalls != 0 {
			t.Fatalf("ResolveSourceSigner() error/calls = %v/%d", err, manager.walletCalls)
		}
	})
}

func TestNewRegistryEVMSweepSourceSignerResolverRejectsInvalidConfiguration(t *testing.T) {
	generator := keywallet.NewBIP44KeyGenerator(evmSweepResolverTestMnemonic, "")
	manager := &evmSweepResolverManager{blockchainID: uuid.New()}

	if _, err := newRegistryEVMSweepSourceSignerResolver(
		nil, generator, evmSweepResolverChainID, 60,
	); err == nil {
		t.Fatal("nil manager was accepted")
	}
	var typedNilManager *evmSweepResolverManager
	if _, err := newRegistryEVMSweepSourceSignerResolver(
		typedNilManager, generator, evmSweepResolverChainID, 60,
	); err == nil {
		t.Fatal("typed nil manager was accepted")
	}
	if _, err := newRegistryEVMSweepSourceSignerResolver(
		&evmSweepResolverManager{}, generator, evmSweepResolverChainID, 60,
	); err == nil {
		t.Fatal("manager without a blockchain ID was accepted")
	}
	if _, err := newRegistryEVMSweepSourceSignerResolver(
		manager, nil, evmSweepResolverChainID, 60,
	); err == nil {
		t.Fatal("nil key generator was accepted")
	}
	typedNilGenerator := keywallet.NewBIP44KeyGenerator(
		evmSweepResolverTestMnemonic,
		"",
	)
	typedNilGenerator = nil
	if _, err := newRegistryEVMSweepSourceSignerResolver(
		manager, typedNilGenerator, evmSweepResolverChainID, 60,
	); err == nil {
		t.Fatal("typed nil key generator was accepted")
	}
	if _, err := newRegistryEVMSweepSourceSignerResolver(
		manager, generator, 0, 60,
	); err == nil {
		t.Fatal("zero EIP-155 chain ID was accepted")
	}
	if _, err := newRegistryEVMSweepSourceSignerResolver(
		manager,
		keywallet.NewBIP84KeyGenerator(evmSweepResolverTestMnemonic, ""),
		evmSweepResolverChainID,
		60,
	); err == nil {
		t.Fatal("non-BIP-44 key generator was accepted")
	}
	if _, err := newRegistryEVMSweepSourceSignerResolver(
		manager, generator, evmSweepResolverChainID, firstHardenedBIP32Index,
	); err == nil {
		t.Fatal("hardened coin type was accepted")
	}
}

type evmSweepResolverManager struct {
	blockchainID   uuid.UUID
	wallet         *ethwallet.EthereumWallet
	getWalletErr   error
	onWalletLookup func()
	formatSecret   string
	walletLookup   string
	walletCalls    int
}

func (manager *evmSweepResolverManager) String() string {
	return manager.formatSecret
}

func (manager *evmSweepResolverManager) GetWallet(
	address string,
) (*ethwallet.EthereumWallet, error) {
	manager.walletLookup = address
	manager.walletCalls++
	if manager.onWalletLookup != nil {
		manager.onWalletLookup()
	}
	return manager.wallet, manager.getWalletErr
}

func (manager *evmSweepResolverManager) GetBlockchainID() uuid.UUID {
	return manager.blockchainID
}

func (*evmSweepResolverManager) GetBalance(
	ethaddress.EthereumAddress,
	bool,
	[]ethaddress.EthereumAddress,
) (ethmodels.EthereumWalletBalance, error) {
	panic("unexpected GetBalance call")
}

func (*evmSweepResolverManager) CreateWallet() (*ethwallet.EthereumWallet, error) {
	panic("unexpected CreateWallet call")
}

func (*evmSweepResolverManager) GetWallets(bool) ([]*ethwallet.EthereumWallet, error) {
	panic("unexpected GetWallets call")
}

func (*evmSweepResolverManager) GetMainWallet() (*ethwallet.EthereumWallet, error) {
	panic("unexpected GetMainWallet call")
}

func (*evmSweepResolverManager) GetEthClient() *ethereum.EthClient {
	panic("unexpected GetEthClient call")
}

func evmSweepResolverWallet(t *testing.T, privateKeyHex string) *ethwallet.EthereumWallet {
	t.Helper()
	privateKey, err := crypto.HexToECDSA(privateKeyHex)
	if err != nil {
		t.Fatalf("decode resolver private key fixture: %v", err)
	}
	return ethwallet.NewEthereumWallet(privateKey, nil)
}

func evmSweepResolverDerivedWallet(
	t *testing.T,
	generator keywallet.KeyGenerator,
	coinType uint32,
	index uint32,
) *ethwallet.EthereumWallet {
	t.Helper()
	privateKey, err := generator.CreatePrivateKey(coinType, 0, 0, index)
	if err != nil {
		t.Fatalf("derive resolver wallet fixture: %v", err)
	}
	return ethwallet.NewEthereumWallet(privateKey, nil)
}

func evmSweepResolverIdentity(
	blockchainID uuid.UUID,
	signer *ethwallet.EthereumWallet,
	coinType uint32,
	index uint32,
) evmsweep.SourceSignerIdentity {
	return evmsweep.SourceSignerIdentity{
		Role:            evmsweep.SignerRoleDepositWallet,
		ProjectID:       uuid.New(),
		BlockchainID:    blockchainID,
		EVMSweepItemID:  uuid.New(),
		DepositWalletID: uuid.New(),
		WalletID:        uuid.New(),
		WalletMetaID:    uuid.New(),
		EIP155ChainID:   evmSweepResolverChainID,
		CoinType:        coinType,
		WalletIndex:     index,
		DerivationPath:  fmt.Sprintf("m/44'/%d'/0'/0/%d", coinType, index),
		SourceAddress:   strings.ToLower(signer.GetAddress().Hex()),
	}
}
