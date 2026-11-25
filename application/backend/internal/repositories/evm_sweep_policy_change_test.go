package repositories_test

import (
	"math/big"
	"testing"
	"time"

	"fiatless/internal/evmsweep"

	"github.com/google/uuid"
)

// A console policy change applies at restart. A two-leg sweep between its settled top-up and its token leg must
// still sign that leg: its hold keeps the treasury's lane, so until it finishes every EVM payout waits.
func TestAPolicyChangeMidSweepStillSignsTheEVMTokenLeg(t *testing.T) {
	t.Parallel()
	for _, tokenRetain := range []string{"0.5", "0"} {
		t.Run("token retain "+tokenRetain, func(t *testing.T) {
			fixture := newTwoLegSigningFixture(t)
			settleTwoLegGasTopUp(t, fixture)
			restarted, err := evmsweep.NewPolicySet([]evmsweep.AssetPolicy{
				{ChainID: 8453, AssetKey: "native", MinimumSweepAmount: "0.01", RetainAmount: "0"},
				{ChainID: 8453, AssetKey: "evm:erc20:0x1111111111111111111111111111111111111111",
					MinimumSweepAmount: "1", RetainAmount: tokenRetain},
			})
			if err != nil {
				t.Fatal(err)
			}
			planning, err := evmsweep.NewStore(fixture.db, restarted)
			if err != nil {
				t.Fatal(err)
			}
			executions, err := evmsweep.NewExecutionStore(fixture.db, restarted, fixture.resolver)
			if err != nil {
				t.Fatal(err)
			}

			lease, err := executions.ClaimPreparation(t.Context(), "restarted-token-worker", time.Minute,
				[]uuid.UUID{fixture.asset.BlockchainID})
			if err != nil || lease == nil || lease.Kind != "token_transfer" {
				t.Fatalf("the restarted lane claimed %+v (err %v), want the reserved token leg", lease, err)
			}
			ageTwoLegPlanEvidence(t, fixture, 10*time.Minute)
			balances := &fakeERC20BalanceNode{
				chainID: big.NewInt(8453), tokenBalance: big.NewInt(2_000_000),
				nativeBalance: new(big.Int).SetUint64(1_000_000_000_000_000_000),
			}
			if _, _, err := planning.ObserveERC20Balances(t.Context(), fixture.item.ID,
				erc20ObservationNetwork(t, fixture.erc20ObservationFixture, "restarted-token-rpc", balances),
			); err != nil {
				t.Fatalf("re-observe the topped-up source after the restart: %v", err)
			}
			attempt, err := executions.PrepareSignedAttempt(
				t.Context(), *lease, currentReferenceNonceObservation(t, fixture, *lease, 0))
			if err != nil || attempt == nil || attempt.TxHash == "" {
				t.Fatalf("the reserved token leg did not sign after the restart: %+v %v", attempt, err)
			}
		})
	}
}
