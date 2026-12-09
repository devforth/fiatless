package evmoutbound

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
)

// USDT's SafeMath assert on a balance it cannot pay: geth answered -32000 "invalid opcode: INVALID", and today's
// providers (PublicNode, BlastAPI's reth, dRPC) answer -32003 "EVM error: InvalidFEOpcode". Either fails the payout by
// name on its first attempt, rather than spending all ten and ending attempts_exhausted.
func TestUSDTsAssertFailsThePayoutAtOnceAsGethAndRethAnswerIt(t *testing.T) {
	t.Parallel()
	for name, answer := range map[string]testutil.RecordedRPCError{
		"geth": {Code: -32000, Message: "invalid opcode: INVALID"},
		"reth": testutil.RecordedEthCallError(t, "ethereum-mainnet-usdt-estimategas-overdrawn-reth.json"),
	} {
		t.Run(name, func(t *testing.T) {
			fixture := seedTokenRefusal(t)
			withdrawalID := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "40")
			fake := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000), refuse: func(call ethereum.CallMsg) error {
				if transferRecipient(call) == common.HexToAddress(storeDestination) {
					return answer
				}
				return nil
			}}
			asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: fake},
				func(worker *Worker) { cycle(t, worker, 1) })
			if got, want := failure(t, fixture, withdrawalID), "failed/"+treasurycustody.TokenRefusesTransfer+"/1/0"; got != want {
				t.Fatalf("the %s answer leaves the payout %s, want %s", name, got, want)
			}
		})
	}
}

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
