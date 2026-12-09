package tron

import (
	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/wallets/core"
	"github.com/devforth/fiatless/application/backend/pkg/blockchains/kernel"
	tron_wallet "github.com/devforth/fiatless/application/backend/pkg/blockchains/tron/wallet"
	"github.com/devforth/fiatless/application/backend/pkg/utils"
	"github.com/devforth/fiatless/application/backend/pkg/wallet"
)

type WalletManager struct {
	*core.Manager[*tron_wallet.TronWallet]
}

func NewWalletManager(generator *wallet.BIPKeyGenerator, repositories *repositories.Repositories, network kernel.TronNetwork) *WalletManager {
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
				return tron_wallet.NewTronWallet(priv), nil
			},
			AddressOf: func(w *tron_wallet.TronWallet) string { return w.GetAddress().String() },
		}),
	}
}
