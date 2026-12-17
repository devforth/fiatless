package evm

import (
	eth_wallet "github.com/devforth/fiatless/application/backend/internal/blockchains/ethereum/utils/wallet"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	wallet_types "github.com/devforth/fiatless/application/backend/internal/wallet"
	"github.com/devforth/fiatless/application/backend/internal/wallets/core"

	"github.com/google/uuid"
)

type WalletManager struct {
	*core.Manager[*eth_wallet.EthereumWallet]
	blockchainID uuid.UUID
}

func NewWalletManager(keyGenerator *wallet_types.BIPKeyGenerator, repositories *repositories.Repositories, blockchainID uuid.UUID, coinType uint32) *WalletManager {
	return &WalletManager{
		Manager: core.New(core.Driver[*eth_wallet.EthereumWallet]{
			Repos:          repositories,
			BlockchainID:   blockchainID,
			DerivationPath: func(index uint32) string { return keyGenerator.GetDerivationPath(coinType, 0, 0, index) },
			Derive: func(index uint32) (*eth_wallet.EthereumWallet, error) {
				priv, err := keyGenerator.CreatePrivateKey(coinType, 0, 0, index)
				if err != nil {
					return nil, err
				}
				return eth_wallet.NewEthereumWallet(priv), nil
			},
			AddressOf: func(w *eth_wallet.EthereumWallet) string { return w.GetAddress().String() },
		}),
		blockchainID: blockchainID,
	}
}

func (m *WalletManager) GetBlockchainID() uuid.UUID { return m.blockchainID }
