package solana

import (
	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/wallets/core"
	"github.com/devforth/fiatless/application/backend/pkg/blockchains/kernel"
	solana_wallet "github.com/devforth/fiatless/application/backend/pkg/blockchains/solana/wallet"
	"github.com/devforth/fiatless/application/backend/pkg/utils"
	"github.com/devforth/fiatless/application/backend/pkg/wallet"
)

type WalletManager struct {
	*core.Manager[*solana_wallet.SolanaWallet]
}

func NewWalletManager(generator *wallet.SLIP10Ed25519KeyGenerator, repositories *repositories.Repositories, network kernel.SolanaNetwork) *WalletManager {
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
				return solana_wallet.NewSolanaWallet(&priv), nil
			},
			AddressOf: func(w *solana_wallet.SolanaWallet) string { return w.GetAddress().String() },
		}),
	}
}
