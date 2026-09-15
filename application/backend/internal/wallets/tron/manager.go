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

// WalletManager is the Tron wallet manager. The generic core.Manager (embedded)
// provides all wallet/address behavior; this type adds only the Tron-specific
// surface — the RPC client the block-scan tasks reach for via .Client.
type WalletManager struct {
	*core.Manager[*tron_wallet.TronWallet]
	Client *client.Tron
}

func NewWalletManager(generator *wallet.BIPKeyGenerator, client *client.Tron, repositories *repositories.Repositories, network kernel.TronNetwork) *WalletManager {
	return &WalletManager{
		Manager: core.New(core.Driver[*tron_wallet.TronWallet]{
			Repos:        repositories,
			BlockchainID: constants.GetTronBlockchainID(network),
			// Ask the generator for the path spelling rather than hand-writing
			// it (the XRPL manager's pattern, and the warning the Solana
			// manager carries). This string is recorded in the IMMUTABLE
			// chain_signer_bindings row, so a copy that drifts from what the
			// generator derives is permanent. Same arguments as Derive below,
			// so the recorded path and the derivation cannot disagree.
			// TestGetDerivationPathSpelling pins the resulting spelling.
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
