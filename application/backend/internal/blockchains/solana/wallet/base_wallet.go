package wallet

import (
	"crypto/ed25519"
	"github.com/devforth/fiatless/application/backend/internal/blockchains/solana/address"
)

type BaseSolanaWallet struct {
	PrivateKey *ed25519.PrivateKey
}

func (w *BaseSolanaWallet) GetAddress() *address.SolanaAddress {
	address, err := address.NewSolanaAddressFromPrivateKey(*w.PrivateKey)
	if err != nil {
		return nil
	}
	return address
}

func (w *BaseSolanaWallet) GetPrivateKey() *ed25519.PrivateKey {
	return w.PrivateKey
}
