package wallet

import (
	"crypto/ecdsa"
	"github.com/devforth/fiatless/application/backend/internal/blockchains/tron/address"
)

type TronWallet struct {
	PrivateKey *ecdsa.PrivateKey
}

func NewTronWallet(privateKey *ecdsa.PrivateKey) *TronWallet {
	return &TronWallet{PrivateKey: privateKey}
}

func (w *TronWallet) GetAddress() *address.TronAddress {
	address, err := address.NewTronAddressFromPrivateKey(w.PrivateKey)
	if err != nil {
		return nil
	}
	return address
}

func (w *TronWallet) GetPrivateKey() *ecdsa.PrivateKey {
	return w.PrivateKey
}
