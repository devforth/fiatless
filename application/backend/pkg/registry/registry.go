package registry

import (
	"errors"
	"fmt"

	"github.com/devforth/fiatless/application/backend/pkg/blockchains/ethereum/utils/wallet"

	"github.com/google/uuid"
)

type EVMWalletManager interface {
	GetWallet(address string) (*wallet.EthereumWallet, error)
	GetMainWallet() (*wallet.EthereumWallet, error)
	GetBlockchainID() uuid.UUID
}

type Registry struct {
	evmManagers map[int64]EVMWalletManager
}

func NewRegistry() *Registry {
	return &Registry{
		evmManagers: make(map[int64]EVMWalletManager),
	}
}

func (r *Registry) RegisterEVMManager(chainID int64, manager EVMWalletManager) error {
	if r == nil || r.evmManagers == nil {
		return errors.New("EVM registry is not initialized")
	}
	if chainID <= 0 || manager == nil || manager.GetBlockchainID() == uuid.Nil {
		return errors.New("positive EVM chain ID and manager blockchain ID are required")
	}
	if _, exists := r.evmManagers[chainID]; exists {
		return fmt.Errorf("EVM chain ID %d is already registered", chainID)
	}
	for incumbentChainID, incumbent := range r.evmManagers {
		if incumbent.GetBlockchainID() == manager.GetBlockchainID() {
			return fmt.Errorf(
				"EVM blockchain %s is already registered as chain ID %d",
				manager.GetBlockchainID(), incumbentChainID,
			)
		}
	}
	r.evmManagers[chainID] = manager
	return nil
}

func (r *Registry) RemoveEVMManager(chainID int64) {
	if r != nil {
		delete(r.evmManagers, chainID)
	}
}

func (r *Registry) GetEVMManagers() map[int64]EVMWalletManager {
	managers := make(map[int64]EVMWalletManager, len(r.evmManagers))
	for chainID, manager := range r.evmManagers {
		managers[chainID] = manager
	}
	return managers
}

func (r *Registry) HasEVMManagers() bool {
	return len(r.evmManagers) > 0
}
