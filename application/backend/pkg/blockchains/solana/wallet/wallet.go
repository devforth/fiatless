package wallet

import (
	"crypto/ed25519"
)

type SolanaWallet struct {
	BaseSolanaWallet
}

func NewSolanaWallet(privateKey *ed25519.PrivateKey) *SolanaWallet {
	return &SolanaWallet{
		BaseSolanaWallet: BaseSolanaWallet{
			PrivateKey: privateKey,
		},
	}
}
