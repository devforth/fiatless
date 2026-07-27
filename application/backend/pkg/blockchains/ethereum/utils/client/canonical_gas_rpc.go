package client

import (
	"context"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
)

// EstimateGasAtCanonicalHash estimates one simple sweep call against an exact
// canonical state. Fee fields are deliberately omitted so an ERC-20 source
// with no native balance can still be simulated before its gas-funding leg.
func (c *EthereumClient) EstimateGasAtCanonicalHash(
	ctx context.Context,
	call ethereum.CallMsg,
	blockHash common.Hash,
) (uint64, error) {
	if c == nil || c.rpcClient == nil {
		return 0, ErrUninitialized
	}
	if ctx == nil || blockHash == (common.Hash{}) || call.From == (common.Address{}) ||
		call.To == nil || *call.To == (common.Address{}) || call.Gas != 0 ||
		call.GasPrice != nil || call.GasFeeCap != nil || call.GasTipCap != nil ||
		len(call.AccessList) != 0 || call.BlobGasFeeCap != nil || len(call.BlobHashes) != 0 ||
		len(call.AuthorizationList) != 0 || len(call.Data) > maxOutboundTransactionBytes ||
		(call.Value != nil && (call.Value.Sign() < 0 || call.Value.BitLen() > 256)) {
		return 0, ErrInvalidCanonicalStateResponse
	}

	args := map[string]any{"from": call.From, "to": call.To}
	if len(call.Data) != 0 {
		args["input"] = hexutil.Bytes(call.Data)
	}
	if call.Value != nil {
		args["value"] = (*hexutil.Big)(call.Value)
	}
	selector := gethrpc.BlockNumberOrHashWithHash(blockHash, true)
	var raw *hexutil.Uint64
	if err := c.rpcClient.CallContext(
		ctx, &raw, "eth_estimateGas", args, selector,
	); err != nil {
		return 0, canonicalStateRPCFailure(ctx, err)
	}
	if raw == nil || *raw == 0 {
		return 0, ErrInvalidCanonicalStateResponse
	}
	return uint64(*raw), nil
}
