package registry

import (
	"testing"

	"fiatless/pkg/blockchains/ethereum"
	ethmodels "fiatless/pkg/blockchains/ethereum/models"
	"fiatless/pkg/blockchains/ethereum/utils/address"
	ethwallet "fiatless/pkg/blockchains/ethereum/utils/wallet"

	"github.com/google/uuid"
)

type registryTestManager struct {
	id uuid.UUID
}

func (m registryTestManager) GetBalance(address.EthereumAddress, bool, []address.EthereumAddress) (ethmodels.EthereumWalletBalance, error) {
	return ethmodels.EthereumWalletBalance{}, nil
}
func (m registryTestManager) CreateWallet() (*ethwallet.EthereumWallet, error) { return nil, nil }
func (m registryTestManager) GetWallet(string) (*ethwallet.EthereumWallet, error) {
	return nil, nil
}
func (m registryTestManager) GetWallets(bool) ([]*ethwallet.EthereumWallet, error) {
	return nil, nil
}
func (m registryTestManager) GetMainWallet() (*ethwallet.EthereumWallet, error) { return nil, nil }
func (m registryTestManager) GetBlockchainID() uuid.UUID                        { return m.id }
func (m registryTestManager) GetEthClient() *ethereum.EthClient                 { return nil }

func TestRegisterEVMManagerRejectsOverwriteAndIdentityCollision(t *testing.T) {
	registry := NewRegistry()
	first := registryTestManager{id: uuid.New()}
	if err := registry.RegisterEVMManager(1, first); err != nil {
		t.Fatalf("register first manager: %v", err)
	}
	if err := registry.RegisterEVMManager(1, registryTestManager{id: uuid.New()}); err == nil {
		t.Fatal("registry overwrote an existing numeric chain ID")
	}
	if err := registry.RegisterEVMManager(2, first); err == nil {
		t.Fatal("registry registered one blockchain UUID under two chain IDs")
	}
	manager, err := registry.GetEVMManager(1)
	if err != nil || manager.GetBlockchainID() != first.id {
		t.Fatalf("incumbent manager changed: %#v, %v", manager, err)
	}
}

func TestRegisterEVMManagerRejectsInvalidIdentity(t *testing.T) {
	registry := NewRegistry()
	if err := registry.RegisterEVMManager(0, registryTestManager{id: uuid.New()}); err == nil {
		t.Fatal("registry accepted a non-positive chain ID")
	}
	if err := registry.RegisterEVMManager(1, registryTestManager{}); err == nil {
		t.Fatal("registry accepted an empty blockchain ID")
	}
}

var _ EVMWalletManager = registryTestManager{}
