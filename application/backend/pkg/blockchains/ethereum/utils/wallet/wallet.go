package wallet

import (
	"crypto/ecdsa"
)

type EthereumWallet struct {
	BaseEthereumWallet
}

func NewEthereumWallet(privateKey *ecdsa.PrivateKey) *EthereumWallet {
	return &EthereumWallet{
		BaseEthereumWallet: BaseEthereumWallet{
			PrivateKey: privateKey,
		},
	}
}
