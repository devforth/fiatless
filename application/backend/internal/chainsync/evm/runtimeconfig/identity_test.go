package runtimeconfig_test

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtimeconfig"
)

type chainIDRPCFixture struct {
	chainID *big.Int
	err     error
}

func (fixture chainIDRPCFixture) ChainID(context.Context) (*big.Int, error) {
	if fixture.chainID == nil {
		return nil, fixture.err
	}
	return new(big.Int).Set(fixture.chainID), fixture.err
}

func TestVerifyRPCChainID(t *testing.T) {
	if err := runtimeconfig.VerifyRPCChainID(context.Background(), chainIDRPCFixture{chainID: big.NewInt(56)}, 56); err != nil {
		t.Fatalf("verify matching identity: %v", err)
	}

	tests := []struct {
		name     string
		rpc      runtimeconfig.ChainIDRPC
		expected int64
		contains string
	}{
		{name: "nil client", expected: 1, contains: "requires a node"},
		{name: "nonpositive expected", rpc: chainIDRPCFixture{chainID: big.NewInt(1)}, contains: "positive configured"},
		{name: "provider failure", rpc: chainIDRPCFixture{err: errors.New("unavailable")}, expected: 1, contains: "unavailable"},
		{name: "nil identity", rpc: chainIDRPCFixture{}, expected: 1, contains: "invalid chain ID"},
		{name: "zero identity", rpc: chainIDRPCFixture{chainID: big.NewInt(0)}, expected: 1, contains: "invalid chain ID"},
		{name: "overflow identity", rpc: chainIDRPCFixture{chainID: new(big.Int).Lsh(big.NewInt(1), 80)}, expected: 1, contains: "invalid chain ID"},
		{name: "mismatch", rpc: chainIDRPCFixture{chainID: big.NewInt(1)}, expected: 56, contains: "differs from configured"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := runtimeconfig.VerifyRPCChainID(context.Background(), test.rpc, test.expected)
			if err == nil || !strings.Contains(err.Error(), test.contains) {
				t.Fatalf("identity error = %v, want containing %q", err, test.contains)
			}
		})
	}
}

func TestVerifyRPCChainIDHonorsCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := runtimeconfig.VerifyRPCChainID(ctx, chainIDRPCFixture{chainID: big.NewInt(1)}, 1)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled identity error = %v", err)
	}
}
