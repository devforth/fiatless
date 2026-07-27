package client

import (
	"context"
	"math/big"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
)

// CodeAtCanonicalHash reads account code at one exact canonical block. Empty
// code is a valid response; null is not.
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

// CallAtCanonicalHash executes a read-only call at one exact canonical block.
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
