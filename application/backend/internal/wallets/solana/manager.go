package solana

import (
	"fiatless/internal/constants"
	"fiatless/internal/repositories"
	"fiatless/internal/wallets/core"
	"fiatless/pkg/blockchains/kernel"
	"fiatless/pkg/blockchains/solana/address"
	"fiatless/pkg/blockchains/solana/client"
	solana_wallet "fiatless/pkg/blockchains/solana/wallet"
	"fiatless/pkg/utils"
	"fiatless/pkg/wallet"
)

// WalletManager is the Solana wallet manager. The generic core.Manager (embedded)
// provides all wallet/address behavior; this type adds only the Solana-specific
// surface — the RPC client the block-scan/transaction tasks reach for via .Client.
type WalletManager struct {
	*core.Manager[*solana_wallet.SolanaWallet, address.SolanaAddress]
	Client *client.Solana
}

func NewWalletManager(generator wallet.Ed25519KeyGenerator, client *client.Solana, repositories *repositories.Repositories, network kernel.SolanaNetwork) *WalletManager {
	return &WalletManager{
		Manager: core.New(core.Driver[*solana_wallet.SolanaWallet, address.SolanaAddress]{
			Repos:        repositories,
			BlockchainID: constants.GetSolanaBlockchainID(network),
			// Ask the generator for the path spelling rather than hand-writing
			// it (the XRPL manager's pattern). A hand-written string here once
			// drifted from what SLIP-10 ed25519 actually derives — it wrote an
			// unhardened change/index while every derived segment is hardened —
			// and this string is recorded in the IMMUTABLE chain_signer_bindings
			// row. Same arguments as Derive below, so the recorded path and the
			// derivation cannot disagree.
			DerivationPath: func(index uint32) string { return generator.GetDerivationPath(utils.SolanaCoinType, 0, 0, index) },
			Derive: func(index uint32) (*solana_wallet.SolanaWallet, error) {
				priv, err := generator.CreateEd25519PrivateKey(utils.SolanaCoinType, 0, 0, index)
				if err != nil {
					return nil, err
				}
				return solana_wallet.NewSolanaWallet(&priv, client), nil
			},
			AddressOf: func(w *solana_wallet.SolanaWallet) string { return w.GetAddress().String() },
			ParseAddress: func(s string) (address.SolanaAddress, error) {
				a, err := address.NewSolanaAddressFromString(s)
				if err != nil {
					return address.SolanaAddress{}, err
				}
				return *a, nil
			},
		}),
		Client: client,
	}
}
