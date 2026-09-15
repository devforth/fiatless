package client

import (
	"context"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
)

// ErrUninitialized is returned when canonical node capabilities are invoked
// on a nil or incompletely constructed Ethereum client.
var ErrUninitialized = errors.New("ethereum client is not initialized")

// ErrInvalidCanonicalStateResponse means a node returned a value that cannot
// be an EVM uint256 state value. It never contains provider response text.
var ErrInvalidCanonicalStateResponse = errors.New("invalid ethereum canonical state response")

// CanonicalStateRPCError keeps provider responses and transport details out of
// ordinary logs while retaining the cause for classification.
type CanonicalStateRPCError struct{ cause error }

func (e *CanonicalStateRPCError) Error() string {
	return "ethereum canonical state RPC request failed"
}

func (e *CanonicalStateRPCError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func canonicalStateRPCFailure(ctx context.Context, cause error) *CanonicalStateRPCError {
	if ctx != nil && ctx.Err() != nil {
		cause = ctx.Err()
	}
	return &CanonicalStateRPCError{cause: cause}
}

func (c *EthereumClient) canonicalRPCClient() (*ethclient.Client, error) {
	if c == nil || c.ethClient == nil {
		return nil, ErrUninitialized
	}
	return c.ethClient, nil
}

// ChainID forwards the authoritative node identity query.
func (c *EthereumClient) ChainID(ctx context.Context) (*big.Int, error) {
	ethClient, err := c.canonicalRPCClient()
	if err != nil {
		return nil, err
	}
	return ethClient.ChainID(ctx)
}

// HeaderByNumber forwards an authoritative header query, including the
// standard safe/finalized negative block tags used by the canonical scanner.
func (c *EthereumClient) HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error) {
	ethClient, err := c.canonicalRPCClient()
	if err != nil {
		return nil, err
	}
	return ethClient.HeaderByNumber(ctx, number)
}

// BlockByNumber forwards an authoritative full-block query.
func (c *EthereumClient) BlockByNumber(ctx context.Context, number *big.Int) (*types.Block, error) {
	ethClient, err := c.canonicalRPCClient()
	if err != nil {
		return nil, err
	}
	return ethClient.BlockByNumber(ctx, number)
}

// TransactionReceipt forwards an authoritative transaction-receipt query.
func (c *EthereumClient) TransactionReceipt(ctx context.Context, hash common.Hash) (*types.Receipt, error) {
	ethClient, err := c.canonicalRPCClient()
	if err != nil {
		return nil, err
	}
	return ethClient.TransactionReceipt(ctx, hash)
}

// CallContext forwards one untyped JSON-RPC call. The canonical source uses
// it for the methods ethclient cannot express or cannot decode: a block
// carrying a transaction type go-ethereum does not know, eth_getBlockReceipts,
// and the trace methods. Errors are returned as the transport produced them
// so the source can tell a missing method from a failing node.
func (c *EthereumClient) CallContext(ctx context.Context, result any, method string, args ...any) error {
	if c == nil || c.rpcClient == nil {
		return ErrUninitialized
	}
	return c.rpcClient.CallContext(ctx, result, method, args...)
}

// BatchCallContext forwards several JSON-RPC calls in one HTTP request. The
// rate limiter counts the request once; each element carries its own error.
func (c *EthereumClient) BatchCallContext(ctx context.Context, batch []gethrpc.BatchElem) error {
	if c == nil || c.rpcClient == nil {
		return ErrUninitialized
	}
	return c.rpcClient.BatchCallContext(ctx, batch)
}

// BalanceAtCanonicalHash reads native balance at one exact canonical block via
// the raw EIP-1898 selector; ethclient.BalanceAtHash uses
// requireCanonical=false, which is not sufficient for spend evidence.
func (c *EthereumClient) BalanceAtCanonicalHash(
	ctx context.Context,
	account common.Address,
	blockHash common.Hash,
) (*big.Int, error) {
	if c == nil || c.rpcClient == nil {
		return nil, ErrUninitialized
	}
	if blockHash == (common.Hash{}) {
		return nil, ErrInvalidCanonicalStateResponse
	}

	var raw *hexutil.Big
	selector := gethrpc.BlockNumberOrHashWithHash(blockHash, true)
	if err := c.rpcClient.CallContext(ctx, &raw, "eth_getBalance", account, selector); err != nil {
		return nil, canonicalStateRPCFailure(ctx, err)
	}
	if raw == nil {
		return nil, ErrInvalidCanonicalStateResponse
	}
	balance := new(big.Int).Set((*big.Int)(raw))
	if balance.Sign() < 0 || balance.BitLen() > 256 {
		return nil, ErrInvalidCanonicalStateResponse
	}
	return balance, nil
}
