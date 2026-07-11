package wallet

import (
	"fiatless/pkg/blockchains/xrpl/client"
	xrpl_models "fiatless/pkg/blockchains/xrpl/models"

	xrpl_types "github.com/Peersyst/xrpl-go/xrpl/transaction/types"
	"github.com/shopspring/decimal"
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

func (w *XRPLWallet) Withdraw(toAddress xrpl_types.Address, amount decimal.Decimal) (xrpl_models.XRPLWithdrawResponse, error) {
	return w.client.Withdraw(w.wallet, toAddress, amount)
}
