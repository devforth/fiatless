package tron

import (
	tron_wallet "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/wallet"
	"github.com/devforth/fiatless/application/backend/internal/chainids"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/wallet"
	"github.com/devforth/fiatless/application/backend/internal/wallets/core"
)

type WalletManager struct {
	*core.Manager[*tron_wallet.TronWallet]
}

func NewWalletManager(generator *wallet.BIPKeyGenerator, repositories *repositories.Repositories, network models.TronNetwork) *WalletManager {
	return &WalletManager{
		Manager: core.New(core.Driver[*tron_wallet.TronWallet]{
			Repos:        repositories,
			BlockchainID: chainids.GetTronBlockchainID(network),
			// From the generator with Derive's arguments: the path is recorded in the immutable chain_signer_bindings.
			DerivationPath: func(index uint32) string { return generator.GetDerivationPath(wallet.TronCoinType, 0, 0, index) },
			Derive: func(index uint32) (*tron_wallet.TronWallet, error) {
				priv, err := generator.CreatePrivateKey(wallet.TronCoinType, 0, 0, index)
				if err != nil {
					return nil, err
				}
				return tron_wallet.NewTronWallet(priv), nil
			},
			AddressOf: func(w *tron_wallet.TronWallet) string { return w.GetAddress().String() },
		}),
	}
}
