package wallet

import (
	"context"
	"crypto/ecdsa"
	"fiatless/pkg/blockchains/tron/address"
	"fiatless/pkg/blockchains/tron/client"
	tron_models "fiatless/pkg/blockchains/tron/models"
	"fiatless/pkg/blockchains/tron/utils"

	"github.com/shopspring/decimal"
)

type TronWallet struct {
	*utils.BaseTronWallet
	client *client.Tron
}

func NewTronWallet(privateKey *ecdsa.PrivateKey, client *client.Tron) *TronWallet {
	return &TronWallet{
		BaseTronWallet: utils.NewBaseTronWallet(privateKey),
		client:         client,
	}
}

func (w *TronWallet) GetBalance() (decimal.Decimal, error) {
	if w.GetAddress() == nil {
		return decimal.Zero, nil
	}
	return w.client.GetAccountBalance(w.GetAddress().String())
}

func (w *TronWallet) Withdraw(toAddress *address.TronAddress, amount decimal.Decimal) (tron_models.TronWithdrawResponse, error) {
	processor := utils.NewWithdrawProcessor(w.client.GetRawClient(), w.BaseTronWallet)
	return processor.Withdraw(context.Background(), toAddress, amount)
}

// SweepNative sends the entire TRX balance (minus fees) to toAddress. A normal
// Withdraw of the full balance can never cover its own fees.
func (w *TronWallet) SweepNative(toAddress *address.TronAddress) (tron_models.TronWithdrawResponse, error) {
	processor := utils.NewWithdrawProcessor(w.client.GetRawClient(), w.BaseTronWallet)
	return processor.WithdrawMax(context.Background(), toAddress)
}

// WithdrawTRC20 transfers `amount` of the given TRC20 token to toAddress. Pass the
// token's decimals (e.g. cached in our DB) to skip an on-chain decimals() lookup;
// pass a value <= 0 to have it read from chain instead.
func (w *TronWallet) WithdrawTRC20(toAddress *address.TronAddress, tokenContractAddress *address.TronAddress, amount decimal.Decimal, decimals int) (tron_models.TronWithdrawResponse, error) {
	processor := utils.NewWithdrawProcessor(w.client.GetRawClient(), w.BaseTronWallet)
	return processor.TransferTRC20Token(context.Background(), tokenContractAddress, toAddress, amount, decimals)
}
