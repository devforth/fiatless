package bitcoin

import (
	"fiatless/internal/constants"
	"fiatless/internal/repositories"
	"fiatless/internal/wallets/core"
	"fiatless/pkg/blockchains/bitcoin/address"
	"fiatless/pkg/blockchains/bitcoin/client"
	"fiatless/pkg/blockchains/bitcoin/wallet"
	"fiatless/pkg/blockchains/kernel"
	"fiatless/pkg/utils"
	wallet_types "fiatless/pkg/wallet"
)

type WalletManager struct {
	*core.Manager[*wallet.BitcoinWallet]
	Client *client.Bitcoin
}

func NewWalletManager(keyGenerator *wallet_types.BIPKeyGenerator, client *client.Bitcoin, repositories *repositories.Repositories, network kernel.BitcoinNetwork, addressType address.BitcoinAddressType) *WalletManager {
	return &WalletManager{
		Manager: core.New(core.Driver[*wallet.BitcoinWallet]{
			Repos:          repositories,
			BlockchainID:   constants.GetBitcoinBlockchainID(network),
			DerivationPath: func(index uint32) string { return keyGenerator.GetDerivationPath(utils.BitcoinCoinType, 0, 0, index) },
			Derive: func(index uint32) (*wallet.BitcoinWallet, error) {
				priv, err := keyGenerator.CreatePrivateKey(utils.BitcoinCoinType, 0, 0, index)
				if err != nil {
					return nil, err
				}
				return wallet.NewBitcoinWallet(priv, client, network, addressType), nil
			},
			AddressOf: func(w *wallet.BitcoinWallet) string { return w.GetAddress().String() },
		}),
		Client: client,
	}
}
