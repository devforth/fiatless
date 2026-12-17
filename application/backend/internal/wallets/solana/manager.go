package solana

import (
	solana_wallet "github.com/devforth/fiatless/application/backend/internal/blockchains/solana/wallet"
	"github.com/devforth/fiatless/application/backend/internal/chainids"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/wallet"
	"github.com/devforth/fiatless/application/backend/internal/wallets/core"
)

type WalletManager struct {
	*core.Manager[*solana_wallet.SolanaWallet]
}

func NewWalletManager(generator *wallet.SLIP10Ed25519KeyGenerator, repositories *repositories.Repositories, network models.SolanaNetwork) *WalletManager {
	return &WalletManager{
		Manager: core.New(core.Driver[*solana_wallet.SolanaWallet]{
			Repos:        repositories,
			BlockchainID: chainids.GetSolanaBlockchainID(network),
			// From the generator with Derive's arguments: the path is recorded in the immutable chain_signer_bindings.
			DerivationPath: func(index uint32) string { return generator.GetDerivationPath(wallet.SolanaCoinType, 0, 0, index) },
			Derive: func(index uint32) (*solana_wallet.SolanaWallet, error) {
				priv, err := generator.CreateEd25519PrivateKey(wallet.SolanaCoinType, 0, 0, index)
				if err != nil {
					return nil, err
				}
				return solana_wallet.NewSolanaWallet(&priv), nil
			},
			AddressOf: func(w *solana_wallet.SolanaWallet) string { return w.GetAddress().String() },
		}),
	}
}
