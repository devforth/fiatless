package grpc

import (
	"context"
	"errors"
	"fmt"

	api_tronpb "fiatless/pkg/proto/tron/api"
	core_tronpb "fiatless/pkg/proto/tron/core"
)

// GetNowBlock and GetBlockByNum return nil on any RPC error; these report it, or deposits get skipped.

func (c *TronClient) CanonicalNowBlock(ctx context.Context) (*api_tronpb.BlockExtention, error) {
	if c == nil || c.client == nil {
		return nil, errors.New("Tron client is not connected")
	}
	block, err := c.client.GetNowBlock2(ctx, &api_tronpb.EmptyMessage{})
	if err != nil {
		return nil, fmt.Errorf("Tron GetNowBlock2: %w", err)
	}
	if block == nil {
		return nil, errors.New("Tron node returned no head block")
	}
	return block, nil
}

func (c *TronClient) CanonicalBlockByNum(
	ctx context.Context, number int64,
) (*api_tronpb.BlockExtention, error) {
	if c == nil || c.client == nil {
		return nil, errors.New("Tron client is not connected")
	}
	if number < 0 {
		return nil, fmt.Errorf("Tron block number %d is negative", number)
	}
	block, err := c.client.GetBlockByNum2(ctx, &api_tronpb.NumberMessage{Num: number})
	if err != nil {
		return nil, fmt.Errorf("Tron GetBlockByNum2(%d): %w", number, err)
	}
	if block == nil {
		return nil, fmt.Errorf("Tron node returned no block at %d", number)
	}
	return block, nil
}

// A block with no transactions legitimately returns an empty list.
func (c *TronClient) CanonicalTransactionInfoByBlockNum(
	ctx context.Context, number int64,
) ([]*core_tronpb.TransactionInfo, error) {
	if c == nil || c.client == nil {
		return nil, errors.New("Tron client is not connected")
	}
	if number < 0 {
		return nil, fmt.Errorf("Tron block number %d is negative", number)
	}
	list, err := c.client.GetTransactionInfoByBlockNum(
		ctx, &api_tronpb.NumberMessage{Num: number})
	if err != nil {
		return nil, fmt.Errorf("Tron GetTransactionInfoByBlockNum(%d): %w", number, err)
	}
	if list == nil {
		return nil, fmt.Errorf("Tron node returned no transaction info for block %d", number)
	}
	return list.TransactionInfo, nil
}
