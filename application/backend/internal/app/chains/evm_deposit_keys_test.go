package chains

import (
	"strings"
	"testing"

	ethwallet "github.com/devforth/fiatless/application/backend/internal/blockchains/ethereum/utils/wallet"
	"github.com/devforth/fiatless/application/backend/internal/chainids"
	"github.com/devforth/fiatless/application/backend/internal/evmoutbound"
	internalmodels "github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	keywallet "github.com/devforth/fiatless/application/backend/internal/wallet"
	evmwalletmanager "github.com/devforth/fiatless/application/backend/internal/wallets/evm"

	"github.com/google/uuid"
)

const evmSweepResolverTestMnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"

// The composed deposit keys sign for a wallet the real manager issued and recorded.
func TestTheDepositKeysResolveARealManagersWallet(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	blockchainID := chainids.GetEthereumBlockchainID(internalmodels.EthereumTestnetSepolia)
	generator := keywallet.NewBIP44KeyGenerator(evmSweepResolverTestMnemonic, "")
	manager := evmwalletmanager.NewWalletManager(generator, repositories.NewRepositories(db), blockchainID, 60)
	if err := manager.Init(); err != nil {
		t.Fatalf("initialize real EVM wallet manager: %v", err)
	}
	treasury, err := manager.GetMainWallet()
	if err != nil {
		t.Fatal(err)
	}
	testutil.BindTreasury(t, db, blockchainID, treasury.GetAddress().String())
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
	depositWalletID := uuid.New()
	resolved, err := keys.Signer(t.Context(), outbound.DepositKey{
		WalletID: depositWalletID, DerivationPath: record.DerivationPath,
		Address: strings.ToLower(signer.GetAddress().Hex()),
	})
	if err != nil {
		t.Fatalf("Signer() with real manager error = %v", err)
	}
	if *resolved.GetAddress() != *signer.GetAddress() {
		t.Fatalf("real-manager deposit key signs as %s, want %s", resolved.GetAddress(), signer.GetAddress())
	}
	if !strings.Contains(resolved.KeyReference(), depositWalletID.String()) {
		t.Fatalf("real-manager signer reference %q omits the deposit wallet %s", resolved.KeyReference(), depositWalletID)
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
