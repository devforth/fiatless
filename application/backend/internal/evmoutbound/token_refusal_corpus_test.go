package evmoutbound

import (
	"errors"
	"math/big"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/mainnetcorpus"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/google/uuid"
)

// Each launch token's recorded mainnet refusal of a transfer its sender cannot pay fails the payout by name on its
// first attempt. Ethereum USDT's SafeMath assert answers -32000 "invalid opcode: INVALID", not a revert.
func TestEveryLaunchTokensRecordedRefusalFailsThePayoutByNameAtOnce(t *testing.T) {
	t.Parallel()
	type corpusHolder struct {
		Holder string `json:"holder"`
		Fresh  string `json:"fresh"`
	}
	tokens := map[string]map[string]string{
		"ethereum": {"USDT": "0xdac17f958d2ee523a2206206994597c13d831ec7", "USDC": "0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48"},
		"bsc":      {"USDT": "0x55d398326f99059ff775485246999027b3197955", "USDC": "0x8ac76a51cc950d9822d68b83fe1ad97b32cd580d"},
	}
	decimals := map[string]int64{"ethereum": 6, "bsc": 18}
	for _, chain := range []string{"ethereum", "bsc"} {
		holder := mainnetcorpus.Subject(t, chain+".holder", func() (corpusHolder, error) {
			return corpusHolder{}, errors.New("replay only")
		})
		node := mainnetcorpus.EVM(t, chain)
		for _, symbol := range []string{"USDT", "USDC"} {
			t.Run(chain+"/"+symbol, func(t *testing.T) {
				token := common.HexToAddress(tokens[chain][symbol])
				// The call TestEVMPayoutEstimatesAndRefusals recorded: one token from an address holding none.
				_, refusal := node.EstimateGas(t.Context(), ethereum.CallMsg{
					From: common.HexToAddress(holder.Fresh), To: &token, Value: new(big.Int),
					Data: erc20TransferData(common.HexToAddress(holder.Holder),
						new(big.Int).Exp(big.NewInt(10), big.NewInt(decimals[chain]), nil)),
				})
				var answer gethrpc.Error
				if !errors.As(refusal, &answer) {
					t.Fatalf("the recorded estimate answered %v, want the node's refusal", refusal)
				}
				fixture := seedTokenRefusal(t)
				withdrawalID := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "40")
				fake := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000), refuse: func(call ethereum.CallMsg) error {
					if transferRecipient(call) == common.HexToAddress(storeDestination) {
						return refusal
					}
					return nil
				}}
				asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: fake},
					func(worker *Worker) { cycle(t, worker, 1) })
				if got, want := failure(t, fixture, withdrawalID),
					"failed/"+treasurycustody.TokenRefusesTransfer+"/1/0"; got != want {
					t.Fatalf("%s refuses with %d %q; the payout is %s, want %s", symbol, answer.ErrorCode(),
						answer.Error(), got, want)
				}
			})
		}
	}
}
