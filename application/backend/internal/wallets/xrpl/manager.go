package xrpl

import (
	"fiatless/internal/constants"
	"fiatless/internal/repositories"
	"fiatless/internal/wallets/core"
	"fiatless/pkg/blockchains/kernel"
	"fiatless/pkg/blockchains/xrpl/client"
	xrpl_wallet "fiatless/pkg/blockchains/xrpl/wallet"
	"fiatless/pkg/utils"
	"fiatless/pkg/wallet"
)

type WalletManager = core.Manager[*xrpl_wallet.XRPLWallet]

func NewWalletManager(generator *wallet.BIPKeyGenerator, client *client.XRPLClient, repositories *repositories.Repositories, network kernel.XRPLNetwork) *WalletManager {
	return core.New(core.Driver[*xrpl_wallet.XRPLWallet]{
		Repos:          repositories,
		BlockchainID:   constants.GetXRPLBlockchainID(network),
		DerivationPath: func(index uint32) string { return generator.GetDerivationPath(utils.XRPLCoinType, 0, 0, index) },
		Derive: func(index uint32) (*xrpl_wallet.XRPLWallet, error) {
			priv, err := generator.CreateBIP32Key(utils.XRPLCoinType, 0, 0, index)
			if err != nil {
				return nil, err
			}
			return xrpl_wallet.NewXRPLWallet(priv, client), nil
		},
		AddressOf: func(w *xrpl_wallet.XRPLWallet) string { return w.GetAddress().String() },
	})
}
