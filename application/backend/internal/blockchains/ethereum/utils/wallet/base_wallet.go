package wallet

import (
	"crypto/ecdsa"
	"github.com/devforth/fiatless/application/backend/internal/blockchains/ethereum/utils/address"
	"math/big"

	"github.com/ethereum/go-ethereum/core/types"
)

type BaseEthereumWallet struct {
	PrivateKey *ecdsa.PrivateKey
}

func (w *BaseEthereumWallet) GetAddress() *address.EthereumAddress {
	address, err := address.NewEthereumAddressFromPrivateKey(w.PrivateKey)
	if err != nil {
		return nil
	}
	return address
}

func NewBaseEthereumWallet(privateKey *ecdsa.PrivateKey) *BaseEthereumWallet {
	return &BaseEthereumWallet{
		PrivateKey: privateKey,
	}
}

func (w *BaseEthereumWallet) GetPrivateKey() *ecdsa.PrivateKey {
	return w.PrivateKey
}

func (w *BaseEthereumWallet) SignTransaction(tx *types.Transaction, chainID *big.Int) (*types.Transaction, error) {
	return types.SignTx(tx, types.LatestSignerForChainID(chainID), w.PrivateKey)
}
