package runtimeconfig

import (
	"context"
	"errors"
	"fmt"
	"math/big"
)

type ChainIDRPC interface {
	ChainID(context.Context) (*big.Int, error)
}

func VerifyRPCChainID(ctx context.Context, rpc ChainIDRPC, expected int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if rpc == nil || expected <= 0 {
		return errors.New("EVM RPC identity preflight requires a node and positive configured chain ID")
	}
	observed, err := rpc.ChainID(ctx)
	if err != nil {
		return fmt.Errorf("read EVM RPC chain ID: %w", err)
	}
	if observed == nil || observed.Sign() <= 0 || !observed.IsInt64() {
		return errors.New("EVM RPC returned an invalid chain ID")
	}
	if observed.Int64() != expected {
		return fmt.Errorf("EVM RPC chain ID %d differs from configured %d", observed.Int64(), expected)
	}
	return nil
}
