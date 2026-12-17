package xrpl

import (
	xrpl_wallet "github.com/devforth/fiatless/application/backend/internal/blockchains/xrpl/wallet"
	"github.com/devforth/fiatless/application/backend/internal/chainids"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/wallet"
	"github.com/devforth/fiatless/application/backend/internal/wallets/core"
)

type WalletManager = core.Manager[*xrpl_wallet.XRPLWallet]

func NewWalletManager(generator *wallet.BIPKeyGenerator, repositories *repositories.Repositories, network models.XRPLNetwork) *WalletManager {
	return core.New(core.Driver[*xrpl_wallet.XRPLWallet]{
		Repos:          repositories,
		BlockchainID:   chainids.GetXRPLBlockchainID(network),
		DerivationPath: func(index uint32) string { return generator.GetDerivationPath(wallet.XRPLCoinType, 0, 0, index) },
		Derive: func(index uint32) (*xrpl_wallet.XRPLWallet, error) {
			priv, err := generator.CreateBIP32Key(wallet.XRPLCoinType, 0, 0, index)
			if err != nil {
				return nil, err
			}
			return xrpl_wallet.NewXRPLWallet(priv), nil
		},
		AddressOf: func(w *xrpl_wallet.XRPLWallet) string { return w.GetAddress().String() },
	})
}
