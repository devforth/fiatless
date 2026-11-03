package client

import (
	"context"
	"math/big"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
)

func (c *EthereumClient) NonceAtCanonicalHash(
	ctx context.Context,
	account common.Address,
	blockHash common.Hash,
) (uint64, error) {
	if c == nil || c.rpcClient == nil {
		return 0, ErrUninitialized
	}
	if ctx == nil || blockHash == (common.Hash{}) {
		return 0, ErrInvalidCanonicalStateResponse
	}
	var raw *hexutil.Uint64
	selector := gethrpc.BlockNumberOrHashWithHash(blockHash, true)
	if err := c.rpcClient.CallContext(ctx, &raw, "eth_getTransactionCount", account, selector); err != nil {
		return 0, canonicalStateRPCFailure(ctx, err)
	}
	if raw == nil {
		return 0, ErrInvalidCanonicalStateResponse
	}
	return uint64(*raw), nil
}

func (c *EthereumClient) FilterLogs(ctx context.Context, query ethereum.FilterQuery) ([]types.Log, error) {
	ethClient, err := c.canonicalRPCClient()
	if err != nil {
		return nil, err
	}
	return ethClient.FilterLogs(ctx, query)
}

// Empty code is a valid answer; null is not.
func (c *EthereumClient) CodeAtCanonicalHash(
	ctx context.Context,
	account common.Address,
	blockHash common.Hash,
) ([]byte, error) {
	if c == nil || c.rpcClient == nil {
		return nil, ErrUninitialized
	}
	if ctx == nil || account == (common.Address{}) || blockHash == (common.Hash{}) {
		return nil, ErrInvalidCanonicalStateResponse
	}

	var raw *hexutil.Bytes
	selector := gethrpc.BlockNumberOrHashWithHash(blockHash, true)
	if err := c.rpcClient.CallContext(ctx, &raw, "eth_getCode", account, selector); err != nil {
		return nil, canonicalStateRPCFailure(ctx, err)
	}
	if raw == nil {
		return nil, ErrInvalidCanonicalStateResponse
	}
	code := make([]byte, len(*raw))
	copy(code, *raw)
	return code, nil
}

// Fee fields are forbidden so the result cannot depend on a current fee quote.
func (c *EthereumClient) CallAtCanonicalHash(
	ctx context.Context,
	call ethereum.CallMsg,
	blockHash common.Hash,
) ([]byte, error) {
	if c == nil || c.rpcClient == nil {
		return nil, ErrUninitialized
	}
	if ctx == nil || blockHash == (common.Hash{}) || call.From == (common.Address{}) ||
		call.To == nil || *call.To == (common.Address{}) || len(call.Data) == 0 ||
		len(call.Data) > maxOutboundTransactionBytes || call.Gas != 0 ||
		call.GasPrice != nil || call.GasFeeCap != nil || call.GasTipCap != nil ||
		len(call.AccessList) != 0 || call.BlobGasFeeCap != nil || len(call.BlobHashes) != 0 ||
		len(call.AuthorizationList) != 0 ||
		(call.Value != nil && (call.Value.Sign() < 0 || call.Value.BitLen() > 256)) {
		return nil, ErrInvalidCanonicalStateResponse
	}

	args := map[string]any{
		"from":  call.From,
		"to":    call.To,
		"input": hexutil.Bytes(call.Data),
	}
	if call.Value != nil {
		args["value"] = (*hexutil.Big)(new(big.Int).Set(call.Value))
	}
	selector := gethrpc.BlockNumberOrHashWithHash(blockHash, true)
	var raw *hexutil.Bytes
	if err := c.rpcClient.CallContext(ctx, &raw, "eth_call", args, selector); err != nil {
		return nil, canonicalStateRPCFailure(ctx, err)
	}
	if raw == nil {
		return nil, ErrInvalidCanonicalStateResponse
	}
	output := make([]byte, len(*raw))
	copy(output, *raw)
	return output, nil
}
