package wallet

import (
	"crypto/ecdsa"
	"fiatless/pkg/blockchains/ethereum"
	"fiatless/pkg/blockchains/ethereum/models"
	"fiatless/pkg/blockchains/ethereum/utils/address"

	"github.com/shopspring/decimal"
)

type EthereumWallet struct {
	BaseEthereumWallet
	EthClient *ethereum.EthClient
}

func NewEthereumWallet(privateKey *ecdsa.PrivateKey, ethereumClient *ethereum.EthClient) *EthereumWallet {
	return &EthereumWallet{
		BaseEthereumWallet: BaseEthereumWallet{
			PrivateKey: privateKey,
		},
		EthClient: ethereumClient,
	}
}

func (w *EthereumWallet) GetBalance(includeETH bool, erc20Tokens []address.EthereumAddress) (models.EthereumWalletBalance, error) {
	balance, err := w.EthClient.GetBalance(*w.GetAddress(), includeETH, erc20Tokens)
	if err != nil {
		return models.EthereumWalletBalance{}, err
	}
	return balance, nil
}

func (w *EthereumWallet) Withdraw(toAddress *address.EthereumAddress, amount decimal.Decimal, tokenAddress *address.EthereumAddress) (models.EthereumWithdrawResponse, error) {
	withdrawResponse, err := w.EthClient.Withdrawal(&w.BaseEthereumWallet, toAddress, amount, tokenAddress)
	if err != nil {
		return models.EthereumWithdrawResponse{}, err
	}
	return withdrawResponse, nil
}

// SweepNative moves the wallet's entire native balance (minus fee) to toAddress.
func (w *EthereumWallet) SweepNative(toAddress *address.EthereumAddress) (models.EthereumWithdrawResponse, error) {
	return w.EthClient.SweepNative(&w.BaseEthereumWallet, toAddress)
}
