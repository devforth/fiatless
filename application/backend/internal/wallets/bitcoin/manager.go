package bitcoin

import (
	"github.com/devforth/fiatless/application/backend/internal/blockchains/bitcoin/address"
	"github.com/devforth/fiatless/application/backend/internal/blockchains/bitcoin/wallet"
	"github.com/devforth/fiatless/application/backend/internal/chainids"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	wallet_types "github.com/devforth/fiatless/application/backend/internal/wallet"
	"github.com/devforth/fiatless/application/backend/internal/wallets/core"
)

type WalletManager struct {
	*core.Manager[*wallet.BitcoinWallet]
}

func NewWalletManager(keyGenerator *wallet_types.BIPKeyGenerator, repositories *repositories.Repositories, network models.BitcoinNetwork, addressType address.BitcoinAddressType) *WalletManager {
	return &WalletManager{
		Manager: core.New(core.Driver[*wallet.BitcoinWallet]{
			Repos:        repositories,
			BlockchainID: chainids.GetBitcoinBlockchainID(network),
			DerivationPath: func(index uint32) string {
				return keyGenerator.GetDerivationPath(wallet_types.BitcoinCoinType, 0, 0, index)
			},
			Derive: func(index uint32) (*wallet.BitcoinWallet, error) {
				priv, err := keyGenerator.CreatePrivateKey(wallet_types.BitcoinCoinType, 0, 0, index)
				if err != nil {
					return nil, err
				}
				return wallet.NewBitcoinWallet(priv, network, addressType), nil
			},
			AddressOf: func(w *wallet.BitcoinWallet) string { return w.GetAddress().String() },
		}),
	}
}
