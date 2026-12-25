package evmoutbound

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/mainnetcorpus"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
)

// The token's own answer, recorded from mainnet, is its refusal; an answer the node gives about itself is not.
func TestOnlyTheTokensOwnAnswerIsItsRefusal(t *testing.T) {
	t.Parallel()
	for _, recorded := range []string{
		"ethereum-mainnet-usdt-self-transfer-zero-from-blacklisted.json",
		"ethereum-mainnet-usdc-self-transfer-zero-from-blacklisted.json",
		"ethereum-mainnet-usdt-self-transfer-zero-paused.json",
		"ethereum-mainnet-usdc-self-transfer-zero-paused.json",
		"ethereum-mainnet-usdt-call-overdrawn-reth.json",
		"ethereum-mainnet-usdt-estimategas-overdrawn-reth.json",
	} {
		if answer := testutil.RecordedEthCallError(t, recorded); !IsTokenRefusal(answer) {
			t.Errorf("%s (%d %q) is not read as the token's refusal", recorded, answer.Code, answer.Message)
		}
	}
	// Each launch token's recorded answer to one token from an address that holds none.
	for _, tc := range []struct {
		chain, symbol, token string
		decimals             int64
	}{
		{"ethereum", "USDT", "0xdac17f958d2ee523a2206206994597c13d831ec7", 6},
		{"ethereum", "USDC", "0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48", 6},
		{"bsc", "USDT", "0x55d398326f99059ff775485246999027b3197955", 18},
		{"bsc", "USDC", "0x8ac76a51cc950d9822d68b83fe1ad97b32cd580d", 18},
	} {
		holder := mainnetcorpus.Subject[struct {
			Holder string `json:"holder"`
			Fresh  string `json:"fresh"`
		}](t, tc.chain+".holder")
		token := common.HexToAddress(tc.token)
		_, refusal := mainnetcorpus.EVM(t, tc.chain).EstimateGas(t.Context(), ethereum.CallMsg{
			From: common.HexToAddress(holder.Fresh), To: &token, Value: new(big.Int),
			Data: erc20TransferData(common.HexToAddress(holder.Holder),
				new(big.Int).Exp(big.NewInt(10), big.NewInt(tc.decimals), nil)),
		})
		if !IsTokenRefusal(refusal) {
			t.Errorf("%s %s's recorded answer %v is not read as the token's refusal", tc.chain, tc.symbol, refusal)
		}
	}
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"geth's assert":                {testutil.RecordedRPCError{Code: -32000, Message: "invalid opcode: INVALID"}, true},
		"a revert by its code alone":   {testutil.RecordedRPCError{Code: 3, Message: "VM Exception"}, true},
		"a revert by its word alone":   {testutil.RecordedRPCError{Code: -32000, Message: "Execution reverted"}, true},
		"a pruned block":               {testutil.RecordedRPCError{Code: -32000, Message: "header not found"}, false},
		"a rate limit":                 {testutil.RecordedRPCError{Code: -32005, Message: "limit exceeded"}, false},
		"reth's code on its own":       {testutil.RecordedRPCError{Code: -32003, Message: "transaction underpriced"}, false},
		"a transport failure":          {errors.New("dial tcp: connection refused"), false},
		"a deadline":                   {context.DeadlineExceeded, false},
		"no error":                     {nil, false},
		"a revert word outside an RPC": {errors.New("execution reverted"), false},
		"Hardhat's revert":             {testutil.RecordedRPCError{Code: -32603, Message: "VM Exception while processing transaction: revert"}, true},
		"an overloaded node":           {testutil.RecordedRPCError{Code: -32603, Message: "request timed out"}, false},
	} {
		if got := IsTokenRefusal(tc.err); got != tc.want {
			t.Errorf("%s is read as the token's refusal = %t, want %t", name, got, tc.want)
		}
	}
}
