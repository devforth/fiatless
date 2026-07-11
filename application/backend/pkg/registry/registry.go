package registry

import (
	"errors"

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

func (r *Registry) RegisterEVMManager(chainId int64, manager EVMWalletManager) {
	r.evmManagers[chainId] = manager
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
