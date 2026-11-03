package evm

import (
	"context"
	"testing"
)

// PublicNode answered nile2's BSC scanner this way for blocks past its receipt retention (2026-10-16 to 10-26).
func TestAReceiptlessAnswerForABlockWithTransactionsIsNamedHistoryUnavailable(t *testing.T) {
	for name, answer := range map[string]any{"an empty list": []any{}, "null": nil} {
		t.Run(name, func(t *testing.T) {
			fixture := newRPCSourceFixture(t)
			rpc := rawFixtureRPC(t, fixture)
			rpc.set(t, "eth_getBlockReceipts "+fixture.block.Hash().Hex(), answer)
			_, err := sourceWith(t, rpc, fixture.chainID, nil).Block(context.Background(), 50)
			requireReadFailure(t, err, NodeHistoryUnavailable)
			if rpc.count("eth_getTransactionReceipt") != 0 {
				t.Fatalf("calls = %v: a pruned answer must not fall back to receipts one at a time", rpc.calls)
			}
		})
	}
}

// geth's history expiry answers this for a block body or its receipts.
func TestGethPrunedHistoryIsNamedHistoryUnavailable(t *testing.T) {
	pruned := &fakeRPCError{code: 4444, message: "pruned history unavailable"}
	for _, key := range []string{"eth_getBlockByNumber 0x32", "eth_getBlockReceipts "} {
		t.Run(key, func(t *testing.T) {
			fixture := newRPCSourceFixture(t)
			rpc := rawFixtureRPC(t, fixture)
			if key == "eth_getBlockReceipts " {
				key += fixture.block.Hash().Hex()
			}
			rpc.errs[key] = pruned
			_, err := sourceWith(t, rpc, fixture.chainID, nil).Block(context.Background(), 50)
			requireReadFailure(t, err, NodeHistoryUnavailable)
		})
	}
}
