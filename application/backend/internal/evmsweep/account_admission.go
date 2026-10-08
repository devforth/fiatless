package evmsweep

import (
	"bytes"
	"context"
	"errors"

	"github.com/ethereum/go-ethereum/common"
)

var (
	// Also refuses EIP-7702 delegated EOAs: their code is a delegation designator.
	ErrUnsupportedSweepAccount = errors.New("EVM sweep source or treasury is not code-free")
	// A false is refused: eth_call returns no logs that could show the transfer moved anything.
	ErrUnsupportedERC20TransferReturn = errors.New("EVM sweep ERC-20 transfer returned neither canonical ABI true nor nothing from a contract")
)

type canonicalAccountCodeRPC interface {
	CodeAtCanonicalHash(context.Context, common.Address, common.Hash) ([]byte, error)
}

func requireCodeFreeSweepAccounts(
	ctx context.Context,
	node canonicalAccountCodeRPC,
	blockHash common.Hash,
	accounts ...common.Address,
) error {
	for _, account := range accounts {
		code, err := node.CodeAtCanonicalHash(ctx, account, blockHash)
		if err != nil {
			return err
		}
		if code == nil || len(code) != 0 {
			return ErrUnsupportedSweepAccount
		}
	}
	return nil
}

// Ethereum USDT's transfer returns nothing and refuses only by reverting; a codeless account also answers nothing.
func requireERC20TransferReturn(
	ctx context.Context,
	node canonicalAccountCodeRPC,
	blockHash common.Hash,
	token common.Address,
	output []byte,
) error {
	want := make([]byte, 32)
	want[31] = 1
	if bytes.Equal(output, want) {
		return nil
	}
	if len(output) != 0 {
		return ErrUnsupportedERC20TransferReturn
	}
	code, err := node.CodeAtCanonicalHash(ctx, token, blockHash)
	if err != nil {
		return &ERC20PlanningRPCError{cause: err}
	}
	if len(code) == 0 {
		return ErrUnsupportedERC20TransferReturn
	}
	return nil
}
