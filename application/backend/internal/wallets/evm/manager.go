package evm

import (
	"fiatless/internal/repositories"
	"fiatless/internal/wallets/core"
	"fiatless/pkg/blockchains/ethereum"
	"fiatless/pkg/blockchains/ethereum/models"
	"fiatless/pkg/blockchains/ethereum/utils/address"
	eth_wallet "fiatless/pkg/blockchains/ethereum/utils/wallet"
	wallet_types "fiatless/pkg/wallet"

	"github.com/google/uuid"
)

// WalletManager is the EVM wallet manager (Ethereum, BSC and dynamic chains). The
// generic core.Manager (embedded) provides wallet/address/index behavior; this
// type adds the EVM-specific surface the routes and block-scan tasks use: the eth
// client, the blockchain id, and balance lookups.
type WalletManager struct {
	*core.Manager[*eth_wallet.EthereumWallet, address.EthereumAddress]
	EthClient    *ethereum.EthClient
	blockchainID uuid.UUID
}

func NewWalletManager(keyGenerator wallet_types.KeyGenerator, client *ethereum.EthClient, repositories *repositories.Repositories, blockchainID uuid.UUID, coinType uint32) *WalletManager {
	return &WalletManager{
		Manager: core.New(core.Driver[*eth_wallet.EthereumWallet, address.EthereumAddress]{
			Repos:          repositories,
			BlockchainID:   blockchainID,
			DerivationPath: func(index uint32) string { return keyGenerator.GetDerivationPath(coinType, 0, 0, index) },
			Derive: func(index uint32) (*eth_wallet.EthereumWallet, error) {
				priv, err := keyGenerator.CreatePrivateKey(coinType, 0, 0, index)
				if err != nil {
					return nil, err
				}
				return eth_wallet.NewEthereumWallet(priv, client), nil
			},
			AddressOf: func(w *eth_wallet.EthereumWallet) string { return w.GetAddress().String() },
			ParseAddress: func(s string) (address.EthereumAddress, error) {
				a, err := address.NewEthereumAddressFromString(s)
				if err != nil {
					return address.EthereumAddress{}, err
				}
				return *a, nil
			},
		}),
		EthClient:    client,
		blockchainID: blockchainID,
	}
}

func (m *WalletManager) GetBlockchainID() uuid.UUID { return m.blockchainID }

func (m *WalletManager) GetEthClient() *ethereum.EthClient { return m.EthClient }

func (m *WalletManager) GetBalance(addr address.EthereumAddress, includeETH bool, erc20Tokens []address.EthereumAddress) (models.EthereumWalletBalance, error) {
	return m.EthClient.GetBalance(addr, includeETH, erc20Tokens)
}
