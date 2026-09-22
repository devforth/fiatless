package tron

import (
	"fiatless/internal/constants"
	"fiatless/internal/repositories"
	"fiatless/internal/wallets/core"
	"fiatless/pkg/blockchains/kernel"
	"fiatless/pkg/blockchains/tron/client"
	tron_wallet "fiatless/pkg/blockchains/tron/wallet"
	"fiatless/pkg/utils"
	"fiatless/pkg/wallet"
)

type WalletManager struct {
	*core.Manager[*tron_wallet.TronWallet]
	Client *client.Tron
}

func NewWalletManager(generator *wallet.BIPKeyGenerator, client *client.Tron, repositories *repositories.Repositories, network kernel.TronNetwork) *WalletManager {
	return &WalletManager{
		Manager: core.New(core.Driver[*tron_wallet.TronWallet]{
			Repos:        repositories,
			BlockchainID: constants.GetTronBlockchainID(network),
			// From the generator with Derive's arguments: the path is recorded in the immutable chain_signer_bindings.
			DerivationPath: func(index uint32) string { return generator.GetDerivationPath(utils.TronCoinType, 0, 0, index) },
			Derive: func(index uint32) (*tron_wallet.TronWallet, error) {
				priv, err := generator.CreatePrivateKey(utils.TronCoinType, 0, 0, index)
				if err != nil {
					return nil, err
				}
				return tron_wallet.NewTronWallet(priv, client), nil
			},
			AddressOf: func(w *tron_wallet.TronWallet) string { return w.GetAddress().String() },
		}),
		Client: client,
	}
}
