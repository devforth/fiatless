package wallet

import (
	"context"
	"crypto/ed25519"
	"fiatless/pkg/blockchains/solana/address"
	"fiatless/pkg/blockchains/solana/client"
	"fiatless/pkg/blockchains/solana/models"

	"github.com/shopspring/decimal"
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

func (w *SolanaWallet) Withdraw(toAddress *address.SolanaAddress, amount decimal.Decimal) (models.SolanaWithdrawResponse, error) {
	// Encode private key to string for TransferSOL
	res, err := w.client.TransferSOL(context.Background(), w.GetExpandedPrivateKey(), *toAddress, amount)
	if err != nil {
		return models.SolanaWithdrawResponse{}, err
	}
	return models.SolanaWithdrawResponse{
		TransactionID: res["transaction_id"],
	}, nil
}
