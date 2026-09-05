package wallet

import (
	"fiatless/pkg/blockchains/xrpl/client"
	xrpl_models "fiatless/pkg/blockchains/xrpl/models"

	"github.com/btcsuite/btcd/btcutil/v2/hdkeychain"
)

type XRPLWallet struct {
	BaseXRPLWallet
	client *client.XRPLClient
}

func NewXRPLWallet(key *hdkeychain.ExtendedKey, client *client.XRPLClient) *XRPLWallet {
	return &XRPLWallet{BaseXRPLWallet: BaseXRPLWallet{wallet: FromBip32Key(key)}, client: client}
}

func (w *XRPLWallet) GetBalance() (*xrpl_models.XRPLWalletBalance, error) {
	balance, err := w.client.GetBalance(w.GetAddress())
	if err != nil {
		return nil, err
	}
	return balance, nil
}
