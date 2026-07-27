package client

import (
	"bytes"
	"context"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

const maxOutboundTransactionBytes = 1 << 20

// ErrInvalidOutboundTransaction means the caller did not provide one canonical
// EVM transaction encoding. It is detected before any network request.
var ErrInvalidOutboundTransaction = errors.New("invalid outbound EVM transaction")

// OutboundRPCError keeps provider responses and transport details out of
// ordinary logs while retaining the cause for deliberate classification.
type OutboundRPCError struct{ cause error }

func (e *OutboundRPCError) Error() string { return "ethereum outbound RPC request failed" }

func (e *OutboundRPCError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (c *EthereumClient) PendingNonceAt(ctx context.Context, account common.Address) (uint64, error) {
	client, err := c.canonicalRPCClient()
	if err != nil {
		return 0, err
	}
	nonce, err := client.PendingNonceAt(ctx, account)
	if err != nil {
		return 0, &OutboundRPCError{cause: err}
	}
	return nonce, nil
}

func (c *EthereumClient) EstimateGas(ctx context.Context, call ethereum.CallMsg) (uint64, error) {
	client, err := c.canonicalRPCClient()
	if err != nil {
		return 0, err
	}
	gas, err := client.EstimateGas(ctx, call)
	if err != nil {
		return 0, &OutboundRPCError{cause: err}
	}
	return gas, nil
}

func (c *EthereumClient) SuggestGasPrice(ctx context.Context) (*big.Int, error) {
	client, err := c.canonicalRPCClient()
	if err != nil {
		return nil, err
	}
	price, err := client.SuggestGasPrice(ctx)
	if err != nil {
		return nil, &OutboundRPCError{cause: err}
	}
	return price, nil
}

func (c *EthereumClient) SuggestGasTipCap(ctx context.Context) (*big.Int, error) {
	client, err := c.canonicalRPCClient()
	if err != nil {
		return nil, err
	}
	tip, err := client.SuggestGasTipCap(ctx)
	if err != nil {
		return nil, &OutboundRPCError{cause: err}
	}
	return tip, nil
}

// TransactionByHash looks up the exact transaction already committed in a
// signed intent. Reconciliation uses it before considering an exact-byte
// rebroadcast, so provider failures remain distinguishable from a true
// ethereum.NotFound result without leaking provider details through Error().
func (c *EthereumClient) TransactionByHash(
	ctx context.Context,
	hash common.Hash,
) (*types.Transaction, bool, error) {
	client, err := c.canonicalRPCClient()
	if err != nil {
		return nil, false, err
	}
	transaction, pending, err := client.TransactionByHash(ctx, hash)
	if err != nil {
		return nil, false, &OutboundRPCError{cause: err}
	}
	return transaction, pending, nil
}

// SendRawTransaction submits the exact canonical bytes already committed in a
// signed_transaction_intent. The provider must return the locally derived hash;
// any error or mismatch remains an ambiguous outcome for reconciliation.
func (c *EthereumClient) SendRawTransaction(ctx context.Context, wire []byte) (common.Hash, error) {
	if c == nil || c.rpcClient == nil {
		return common.Hash{}, ErrUninitialized
	}
	if len(wire) == 0 || len(wire) > maxOutboundTransactionBytes {
		return common.Hash{}, ErrInvalidOutboundTransaction
	}

	var transaction types.Transaction
	if err := transaction.UnmarshalBinary(wire); err != nil {
		return common.Hash{}, ErrInvalidOutboundTransaction
	}
	canonical, err := transaction.MarshalBinary()
	if err != nil || !bytes.Equal(canonical, wire) {
		return common.Hash{}, ErrInvalidOutboundTransaction
	}

	expected := transaction.Hash()
	var returned common.Hash
	if err := c.rpcClient.CallContext(ctx, &returned, "eth_sendRawTransaction", hexutil.Encode(wire)); err != nil {
		return common.Hash{}, &OutboundRPCError{cause: err}
	}
	if returned != expected {
		return common.Hash{}, &OutboundRPCError{cause: errors.New("provider returned a different transaction hash")}
	}
	return returned, nil
}
