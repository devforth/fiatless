package evmoutbound

import (
	"context"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
)

var ErrCanonicalNonceUnreadable = errors.New("EVM nonce at the canonical block is unreadable")

type RawRPC interface {
	CallContext(ctx context.Context, result any, method string, args ...any) error
}

// Raw EIP-1898 selector with requireCanonical: a block off the node's chain is an error, never an answer.
func NonceAtCanonicalBlock(
	ctx context.Context,
	node RawRPC,
	account common.Address,
	blockHash common.Hash,
) (uint64, error) {
	if node == nil || blockHash == (common.Hash{}) {
		return 0, ErrCanonicalNonceUnreadable
	}
	var nonce *hexutil.Uint64
	if err := node.CallContext(ctx, &nonce, "eth_getTransactionCount",
		account, gethrpc.BlockNumberOrHashWithHash(blockHash, true)); err != nil {
		return 0, err
	}
	if nonce == nil {
		return 0, ErrCanonicalNonceUnreadable
	}
	return uint64(*nonce), nil
}
