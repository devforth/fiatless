package grpc

import (
	"context"
	"errors"
	"fmt"

	api_tronpb "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	core_tronpb "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"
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

// Blocks [from, to) in one call; a node behind returns fewer, java-tron at most 100.
func (c *TronClient) CanonicalBlockRange(ctx context.Context, from, to int64) ([]*api_tronpb.BlockExtention, error) {
	if c == nil || c.client == nil {
		return nil, errors.New("Tron client is not connected")
	}
	if from < 0 || to <= from {
		return nil, fmt.Errorf("Tron block range [%d, %d) is empty", from, to)
	}
	list, err := c.client.GetBlockByLimitNext2(ctx, &api_tronpb.BlockLimit{StartNum: from, EndNum: to})
	if err != nil {
		return nil, fmt.Errorf("Tron GetBlockByLimitNext2(%d, %d): %w", from, to, err)
	}
	return list.GetBlock(), nil
}

// An id the node never executed answers an empty info, which the caller refuses by its missing id.
func (c *TronClient) CanonicalTransactionInfoByID(ctx context.Context, id []byte) (*core_tronpb.TransactionInfo, error) {
	if c == nil || c.client == nil {
		return nil, errors.New("Tron client is not connected")
	}
	info, err := c.client.GetTransactionInfoById(ctx, &api_tronpb.BytesMessage{Value: id})
	if err != nil {
		return nil, fmt.Errorf("Tron GetTransactionInfoById: %w", err)
	}
	if info == nil {
		return &core_tronpb.TransactionInfo{}, nil
	}
	return info, nil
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
