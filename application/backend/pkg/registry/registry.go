package registry

import (
	"errors"
	"fmt"

	"fiatless/pkg/blockchains/ethereum"
	"fiatless/pkg/blockchains/ethereum/models"
	"fiatless/pkg/blockchains/ethereum/utils/address"
	"fiatless/pkg/blockchains/ethereum/utils/wallet"

	"github.com/google/uuid"
)

// EVMWalletManager interface defines methods for EVM-compatible wallet managers
type EVMWalletManager interface {
	GetBalance(address address.EthereumAddress, includeETH bool, erc20Tokens []address.EthereumAddress) (models.EthereumWalletBalance, error)
	CreateWallet() (*wallet.EthereumWallet, error)
	GetWallet(address string) (*wallet.EthereumWallet, error)
	GetWallets(excludeMainWallet bool) ([]*wallet.EthereumWallet, error)
	GetMainWallet() (*wallet.EthereumWallet, error)
	GetBlockchainID() uuid.UUID
	GetEthClient() *ethereum.EthClient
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

func (r *Registry) GetEVMManager(chainId int64) (EVMWalletManager, error) {
	manager, ok := r.evmManagers[chainId]
	if !ok {
		return nil, errors.New("EVM manager not found for chain ID")
	}
	return manager, nil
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
