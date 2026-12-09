package withdrawal

import (
	"math/big"

	"github.com/devforth/fiatless/application/backend/pkg/blockchains/ethereum/utils/address"

	"github.com/ethereum/go-ethereum/core/types"
)

type TransactionSigner interface {
	GetAddress() *address.EthereumAddress
	SignTransaction(tx *types.Transaction, chainID *big.Int) (*types.Transaction, error)
}
