package evmsweep

import (
	"bytes"
	"context"
	"errors"

	"github.com/ethereum/go-ethereum/common"
)

var (
	// V1 admits only code-free source and treasury accounts. This rejects both
	// contract accounts and EIP-7702 delegation designators.
	ErrUnsupportedSweepAccount = errors.New("EVM sweep source or treasury is not code-free")
	// V1 requires the canonical ERC-20 ABI boolean true. Empty/no-return and
	// false-return compatibility profiles remain disabled until explicitly reviewed.
	ErrUnsupportedERC20TransferReturn = errors.New("EVM sweep ERC-20 transfer did not return canonical ABI true")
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

func requireCanonicalERC20True(output []byte) error {
	want := make([]byte, 32)
	want[31] = 1
	if !bytes.Equal(output, want) {
		return ErrUnsupportedERC20TransferReturn
	}
	return nil
}
