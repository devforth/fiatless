package registry

import (
	"testing"

	ethwallet "github.com/devforth/fiatless/application/backend/internal/blockchains/ethereum/utils/wallet"

	"github.com/google/uuid"
)

type registryTestManager struct {
	id uuid.UUID
}

func (m registryTestManager) GetWallet(string) (*ethwallet.EthereumWallet, error) {
	return nil, nil
}
func (m registryTestManager) GetMainWallet() (*ethwallet.EthereumWallet, error) { return nil, nil }
func (m registryTestManager) GetBlockchainID() uuid.UUID                        { return m.id }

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
	if manager := registry.GetEVMManagers()[1]; manager == nil || manager.GetBlockchainID() != first.id {
		t.Fatalf("incumbent manager changed: %#v", manager)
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
