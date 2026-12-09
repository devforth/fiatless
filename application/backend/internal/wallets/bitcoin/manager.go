package bitcoin

import (
	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/wallets/core"
	"github.com/devforth/fiatless/application/backend/pkg/blockchains/bitcoin/address"
	"github.com/devforth/fiatless/application/backend/pkg/blockchains/bitcoin/wallet"
	"github.com/devforth/fiatless/application/backend/pkg/blockchains/kernel"
	"github.com/devforth/fiatless/application/backend/pkg/utils"
	wallet_types "github.com/devforth/fiatless/application/backend/pkg/wallet"
)

type WalletManager struct {
	*core.Manager[*wallet.BitcoinWallet]
}

func NewWalletManager(keyGenerator *wallet_types.BIPKeyGenerator, repositories *repositories.Repositories, network kernel.BitcoinNetwork, addressType address.BitcoinAddressType) *WalletManager {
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
				return wallet.NewBitcoinWallet(priv, network, addressType), nil
			},
			AddressOf: func(w *wallet.BitcoinWallet) string { return w.GetAddress().String() },
		}),
	}
}
