package wallet

import (
	"crypto/ecdsa"
	"fiatless/pkg/blockchains/ethereum"
	"fiatless/pkg/blockchains/ethereum/models"
	"fiatless/pkg/blockchains/ethereum/utils/address"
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
