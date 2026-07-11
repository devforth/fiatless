package tron

import (
	"fmt"

	"fiatless/internal/constants"
	"fiatless/internal/repositories"
	"fiatless/internal/wallets/core"
	"fiatless/pkg/blockchains/kernel"
	"fiatless/pkg/blockchains/tron/address"
	"fiatless/pkg/blockchains/tron/client"
	tron_wallet "fiatless/pkg/blockchains/tron/wallet"
	"fiatless/pkg/utils"
	"fiatless/pkg/wallet"
)

// WalletManager is the Tron wallet manager. The generic core.Manager (embedded)
// provides all wallet/address behavior; this type adds only the Tron-specific
// surface — the RPC client the block-scan tasks reach for via .Client.
type WalletManager struct {
	*core.Manager[*tron_wallet.TronWallet, address.TronAddress]
	Client *client.Tron
}

func NewWalletManager(generator wallet.KeyGenerator, client *client.Tron, repositories *repositories.Repositories, network kernel.TronNetwork) *WalletManager {
	return &WalletManager{
		Manager: core.New(core.Driver[*tron_wallet.TronWallet, address.TronAddress]{
			Repos:          repositories,
			BlockchainID:   constants.GetTronBlockchainID(network),
			DerivationPath: func(index uint32) string { return fmt.Sprintf("m/44'/195'/0'/0/%d", index) },
			Derive: func(index uint32) (*tron_wallet.TronWallet, error) {
				priv, err := generator.CreatePrivateKey(utils.TronCoinType, 0, 0, index)
				if err != nil {
					return nil, err
				}
				return tron_wallet.NewTronWallet(priv, client), nil
			},
			AddressOf: func(w *tron_wallet.TronWallet) string { return w.GetAddress().String() },
			ParseAddress: func(s string) (address.TronAddress, error) {
				a, err := address.NewTronAddressFromBase58(s)
				if err != nil {
					return address.TronAddress{}, err
				}
				return *a, nil
			},
		}),
		Client: client,
	}
}
