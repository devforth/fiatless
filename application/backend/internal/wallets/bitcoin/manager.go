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

// WalletManager is the Bitcoin wallet manager. The generic core.Manager (embedded)
// provides wallet/address/index behavior; this type adds the RPC client.
type WalletManager struct {
	*core.Manager[*wallet.BitcoinWallet, address.BitcoinAddress]
	Client *client.Bitcoin
}

// NewWalletManager creates a new Bitcoin wallet manager.
func NewWalletManager(keyGenerator wallet_types.KeyGenerator, client *client.Bitcoin, repositories *repositories.Repositories, network kernel.BitcoinNetwork, addressType address.BitcoinAddressType) *WalletManager {
	return &WalletManager{
		Manager: core.New(core.Driver[*wallet.BitcoinWallet, address.BitcoinAddress]{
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
			ParseAddress: func(s string) (address.BitcoinAddress, error) {
				a, err := address.NewBitcoinAddressFromString(s, network)
				if err != nil {
					return address.BitcoinAddress{}, err
				}
				return *a, nil
			},
		}),
		Client: client,
	}
}
