package repositories_test

import (
	"bytes"
	"errors"
	"math/big"
	"testing"

	"fiatless/internal/evmsweep"

	"github.com/ethereum/go-ethereum/common"
)

// A payout can empty the treasury before a token leg lands, and the leg then writes the treasury's balance from zero.
func TestEVMSweepERC20LegIsPricedForATreasuryThatHoldsNone(t *testing.T) {
	t.Parallel()
	transport := errors.New("dial tcp: i/o timeout")
	for _, test := range []struct {
		name         string
		newHolderGas uint64
		newHolderErr error
		wantGas      int64
	}{
		// Sepolia USDC, measured: 43,322 into a holder and 142,008 into a new one; here 65,000 and 142,008 x 1.2.
		{name: "a new holder dearer than the allowance", newHolderGas: 142_008, wantGas: 170_410},
		{name: "a token that refuses a new holder keeps the allowance",
			newHolderErr: &drainRPCError{message: "execution reverted"}, wantGas: 87_100},
		{name: "an unanswered estimate plans nothing", newHolderErr: transport},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newERC20ObservationFixture(t, "1500.25", "1")
			tokens := big.NewInt(1_200_000_000)
			observation := observeERC20PlanningBalances(t, fixture, tokens, big.NewInt(1_000_000_000_000_000_000))
			node := &fakeERC20PlanningNode{
				chainID: big.NewInt(8453), headerPosition: observation.BlockPosition,
				gasEstimates: []uint64{65_000}, gasPrice: big.NewInt(2),
				newHolderGas: test.newHolderGas, newHolderErr: test.newHolderErr,
			}
			policy := erc20PlanningPolicy()
			policy.GasHeadroomBPS, policy.MaximumGasLimit = 12_000, 200_000
			_, legs, _, err := fixture.store.PlanERC20Legs(t.Context(), fixture.item.ID, observation.ID,
				erc20PlanningNetwork(t, fixture, "primary-fee-rpc", node, policy))
			if len(node.newHolderProbes) != 1 {
				t.Fatalf("new holder estimates = %d, want 1", len(node.newHolderProbes))
			}
			asked, fresh := node.gasProbes[0], node.newHolderProbes[0]
			want := expectedERC20TransferCalldata(t, sweepTreasuryAddress, tokens)
			if fresh.hash != common.HexToHash(observation.BlockHash) || fresh.hash != asked.hash ||
				fresh.call.From != asked.call.From || *fresh.call.To != *asked.call.To ||
				fresh.call.Value.Sign() != 0 || len(fresh.call.Data) != 68 ||
				!bytes.Equal(fresh.call.Data[:16], want[:16]) || !bytes.Equal(fresh.call.Data[36:], want[36:]) ||
				bytes.Contains(fresh.call.Data[16:36], []byte{0}) {
				t.Fatalf("new holder estimate = %+v at %s, want the leg's transfer into a fresh address at %s",
					fresh.call, fresh.hash, observation.BlockHash)
			}
			if test.wantGas == 0 {
				var rpcErr *evmsweep.ERC20PlanningRPCError
				if !errors.As(err, &rpcErr) || !errors.Is(err, transport) {
					t.Fatalf("err = %v, want the planning RPC failure", err)
				}
				assertERC20PlanningRejectedWithoutMutation(t, fixture)
				return
			}
			if err != nil || len(legs) != 1 || legs[0].GasLimit != test.wantGas ||
				legs[0].MaximumFeeAtomic.Coefficient().Cmp(big.NewInt(2*test.wantGas)) != 0 {
				t.Fatalf("token leg = %+v, %v; want gas %d at 2 wei", legs, err, test.wantGas)
			}
		})
	}
}
