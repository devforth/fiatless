package wallet

import (
	"context"
	"crypto/ed25519"
	"fiatless/pkg/blockchains/solana/client"
	"fiatless/pkg/blockchains/solana/models"
)

type SolanaWallet struct {
	BaseSolanaWallet
	client *client.Solana
}

func NewSolanaWallet(privateKey *ed25519.PrivateKey, client *client.Solana) *SolanaWallet {
	return &SolanaWallet{
		BaseSolanaWallet: BaseSolanaWallet{
			PrivateKey: privateKey,
		},
		client: client,
	}
}

func (w *SolanaWallet) GetBalance() (*models.SolanaWalletBalance, error) {
	lamports, err := w.client.GetBalance(context.Background(), *w.GetAddress())
	if err != nil {
		return nil, err
	}
	balance := w.client.LamportsToSOL(lamports)
	return &models.SolanaWalletBalance{
		SOLBalance: balance,
	}, nil
}
