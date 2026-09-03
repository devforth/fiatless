package wallet

import (
	"crypto/ecdsa"
	"fiatless/pkg/blockchains/tron/address"
	"fiatless/pkg/blockchains/tron/client"

	"github.com/shopspring/decimal"
)

type TronWallet struct {
	PrivateKey *ecdsa.PrivateKey
	client     *client.Tron
}

func NewTronWallet(privateKey *ecdsa.PrivateKey, client *client.Tron) *TronWallet {
	return &TronWallet{PrivateKey: privateKey, client: client}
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

func (w *TronWallet) GetBalance() (decimal.Decimal, error) {
	if w.GetAddress() == nil {
		return decimal.Zero, nil
	}
	return w.client.GetAccountBalance(w.GetAddress().String())
}
