package solana

import (
	"fiatless/internal/constants"
	"fiatless/internal/repositories"
	"fiatless/internal/wallets/core"
	"fiatless/pkg/blockchains/kernel"
	"fiatless/pkg/blockchains/solana/client"
	solana_wallet "fiatless/pkg/blockchains/solana/wallet"
	"fiatless/pkg/utils"
	"fiatless/pkg/wallet"
)

type WalletManager struct {
	*core.Manager[*solana_wallet.SolanaWallet]
	Client *client.Solana
}

func NewWalletManager(generator *wallet.SLIP10Ed25519KeyGenerator, client *client.Solana, repositories *repositories.Repositories, network kernel.SolanaNetwork) *WalletManager {
	return &WalletManager{
		Manager: core.New(core.Driver[*solana_wallet.SolanaWallet]{
			Repos:        repositories,
			BlockchainID: constants.GetSolanaBlockchainID(network),
			// From the generator with Derive's arguments: the path is recorded in the immutable chain_signer_bindings.
			DerivationPath: func(index uint32) string { return generator.GetDerivationPath(utils.SolanaCoinType, 0, 0, index) },
			Derive: func(index uint32) (*solana_wallet.SolanaWallet, error) {
				priv, err := generator.CreateEd25519PrivateKey(utils.SolanaCoinType, 0, 0, index)
				if err != nil {
					return nil, err
				}
				return solana_wallet.NewSolanaWallet(&priv, client), nil
			},
			AddressOf: func(w *solana_wallet.SolanaWallet) string { return w.GetAddress().String() },
		}),
		Client: client,
	}
}
