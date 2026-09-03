package wallet

import (
	"fiatless/pkg/blockchains/xrpl/client"
	xrpl_models "fiatless/pkg/blockchains/xrpl/models"

	"github.com/tyler-smith/go-bip32"
)

type XRPLWallet struct {
	BaseXRPLWallet
	client *client.XRPLClient
}

func NewXRPLWallet(bip32Key *bip32.Key, client *client.XRPLClient) *XRPLWallet {
	return &XRPLWallet{BaseXRPLWallet: BaseXRPLWallet{wallet: FromBip32Key(bip32Key)}, client: client}
}

func (w *XRPLWallet) GetBalance() (*xrpl_models.XRPLWalletBalance, error) {
	balance, err := w.client.GetBalance(w.GetAddress())
	if err != nil {
		return nil, err
	}
	return balance, nil
}
