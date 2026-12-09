package xrpl

import (
	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/wallets/core"
	"github.com/devforth/fiatless/application/backend/pkg/blockchains/kernel"
	xrpl_wallet "github.com/devforth/fiatless/application/backend/pkg/blockchains/xrpl/wallet"
	"github.com/devforth/fiatless/application/backend/pkg/utils"
	"github.com/devforth/fiatless/application/backend/pkg/wallet"
)

type WalletManager = core.Manager[*xrpl_wallet.XRPLWallet]

func NewWalletManager(generator *wallet.BIPKeyGenerator, repositories *repositories.Repositories, network kernel.XRPLNetwork) *WalletManager {
	return core.New(core.Driver[*xrpl_wallet.XRPLWallet]{
		Repos:          repositories,
		BlockchainID:   constants.GetXRPLBlockchainID(network),
		DerivationPath: func(index uint32) string { return generator.GetDerivationPath(utils.XRPLCoinType, 0, 0, index) },
		Derive: func(index uint32) (*xrpl_wallet.XRPLWallet, error) {
			priv, err := generator.CreateBIP32Key(utils.XRPLCoinType, 0, 0, index)
			if err != nil {
				return nil, err
			}
			return xrpl_wallet.NewXRPLWallet(priv), nil
		},
		AddressOf: func(w *xrpl_wallet.XRPLWallet) string { return w.GetAddress().String() },
	})
}
