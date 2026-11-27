package chains

import (
	"strings"
	"testing"

	"fiatless/internal/constants"
	"fiatless/internal/evmoutbound"
	"fiatless/internal/evmsweep"
	internalmodels "fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
	evmwalletmanager "fiatless/internal/wallets/evm"
	ethwallet "fiatless/pkg/blockchains/ethereum/utils/wallet"
	keywallet "fiatless/pkg/wallet"

	"github.com/google/uuid"
)

const (
	evmSweepResolverTestMnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	evmSweepResolverChainID      = int64(11_155_111)
)

// The composed keys and the sweep resolver over them resolve a wallet the real manager issued and recorded.
func TestTheDepositKeysResolveARealManagersWallet(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	blockchainID := constants.GetEthereumBlockchainID(internalmodels.EthereumTestnetSepolia)
	generator := keywallet.NewBIP44KeyGenerator(evmSweepResolverTestMnemonic, "")
	manager := evmwalletmanager.NewWalletManager(generator, repositories.NewRepositories(db), blockchainID, 60)
	if err := manager.Init(); err != nil {
		t.Fatalf("initialize real EVM wallet manager: %v", err)
	}
	walletID := uuid.New()
	signer, err := createWallet(t.Context(), db, manager.CreateWallet, walletID)
	if err != nil {
		t.Fatalf("create real managed wallet: %v", err)
	}
	var record internalmodels.Wallet
	if err := db.Where("id = ?", walletID).Take(&record).Error; err != nil {
		t.Fatalf("load real managed wallet: %v", err)
	}
	keys, err := evmoutbound.NewDepositKeys(manager, generator, 60)
	if err != nil {
		t.Fatal(err)
	}
	resolver, err := evmsweep.NewSourceSignerResolver(keys, evmSweepResolverChainID)
	if err != nil {
		t.Fatal(err)
	}
	identity := evmsweep.SourceSignerIdentity{
		Role: evmsweep.SignerRoleDepositWallet, BlockchainID: blockchainID,
		EVMSweepItemID: uuid.New(), DepositWalletID: uuid.New(), WalletID: record.ID, WalletMetaID: record.MetaID,
		EIP155ChainID: evmSweepResolverChainID, CoinType: 60, WalletIndex: record.Index,
		DerivationPath: record.DerivationPath, SourceAddress: strings.ToLower(signer.GetAddress().Hex()),
	}

	resolved, err := resolver.ResolveSourceSigner(t.Context(), identity)
	if err != nil {
		t.Fatalf("ResolveSourceSigner() with real manager error = %v", err)
	}
	for _, component := range []string{
		identity.BlockchainID.String(), identity.DepositWalletID.String(),
		identity.WalletMetaID.String(), identity.WalletID.String(),
	} {
		if !strings.Contains(resolved.SignerKeyReference(), component) {
			t.Fatalf("real-manager signer reference %q omits %q", resolved.SignerKeyReference(), component)
		}
	}
}

type evmSweepResolverManager struct {
	blockchainID uuid.UUID
	wallet       *ethwallet.EthereumWallet
}

func (manager *evmSweepResolverManager) GetWallet(string) (*ethwallet.EthereumWallet, error) {
	return manager.wallet, nil
}

func (manager *evmSweepResolverManager) GetBlockchainID() uuid.UUID { return manager.blockchainID }

func (*evmSweepResolverManager) GetMainWallet() (*ethwallet.EthereumWallet, error) {
	panic("unexpected GetMainWallet call")
}

func evmSweepResolverDerivedWallet(
	t *testing.T, generator *keywallet.BIPKeyGenerator, coinType uint32, index uint32,
) *ethwallet.EthereumWallet {
	t.Helper()
	privateKey, err := generator.CreatePrivateKey(coinType, 0, 0, index)
	if err != nil {
		t.Fatalf("derive resolver wallet fixture: %v", err)
	}
	return ethwallet.NewEthereumWallet(privateKey)
}
