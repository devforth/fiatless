package client

import (
	"context"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
)

// ERC20BalanceAtCanonicalHash reads balanceOf(account) at one exact canonical
// block. The raw EIP-1898 selector is intentional: CallContractAtHash uses
// requireCanonical=false and is therefore not sufficient for spend evidence.
func (c *EthereumClient) ERC20BalanceAtCanonicalHash(
	ctx context.Context,
	account common.Address,
	contract common.Address,
	blockHash common.Hash,
) (*big.Int, error) {
	if c == nil || c.rpcClient == nil {
		return nil, ErrUninitialized
	}
	if ctx == nil || account == (common.Address{}) || contract == (common.Address{}) ||
		blockHash == (common.Hash{}) {
		return nil, ErrInvalidCanonicalStateResponse
	}

	data := make([]byte, 4+32)
	copy(data[:4], crypto.Keccak256([]byte("balanceOf(address)"))[:4])
	copy(data[4+12:], account[:])
	call := map[string]any{
		"from":  account,
		"to":    contract,
		"input": hexutil.Bytes(data),
	}
	selector := gethrpc.BlockNumberOrHashWithHash(blockHash, true)
	var raw *hexutil.Bytes
	if err := c.rpcClient.CallContext(ctx, &raw, "eth_call", call, selector); err != nil {
		return nil, canonicalStateRPCFailure(ctx, err)
	}
	if raw == nil || len(*raw) != 32 {
		return nil, ErrInvalidCanonicalStateResponse
	}
	return new(big.Int).SetBytes(*raw), nil
}
