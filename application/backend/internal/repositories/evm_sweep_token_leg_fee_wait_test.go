package repositories_test

import (
	"errors"
	"math/big"
	"testing"
	"time"

	"fiatless/internal/evmsweep"

	"github.com/google/uuid"
)

// M23: a token leg behind its settled top-up, with the head's base fee past the leg's ceiling, waits under its own
// sentinel, which the worker names and ends the run clean on; the bare conflict failed the run at every claim. It
// signs nothing, spends no attempt past its claim, and signs at the ceiling once the fee is back.
func TestATokenLegBehindItsTopUpWaitsOutAFeePastItsCeiling(t *testing.T) {
	t.Parallel()
	fixture := newTwoLegSigningFixture(t)
	settleTwoLegGasTopUp(t, fixture)
	ageTwoLegPlanEvidence(t, fixture, 10*time.Minute)
	observeFundedTwoLegSource(t, fixture)
	lease, err := fixture.store.ClaimPreparation(
		t.Context(), "fee-wait-worker", time.Minute, []uuid.UUID{fixture.asset.BlockchainID},
	)
	if err != nil || lease == nil || lease.Kind != "token_transfer" {
		t.Fatalf("claim the token leg: lease=%+v err=%v", lease, err)
	}
	attempts := func() int64 {
		return sweepScalar(t, fixture.db, `SELECT attempt_count FROM evm_sweep_leg_executions WHERE id = ?`,
			lease.ExecutionID)
	}
	claimed := attempts()
	ceiling := twoLegLegFeeCeiling(t, fixture, "token_transfer")
	observation := currentReferenceNonceObservation(t, fixture, *lease, 0)
	observation.HeadBaseFeeAtomic = new(big.Int).Add(ceiling, big.NewInt(1))
	if _, err := fixture.store.PrepareSignedAttempt(t.Context(), *lease, observation); !errors.Is(err,
		evmsweep.ErrTokenLegAboveItsCeiling) {
		t.Fatalf("a token leg behind its top-up with the fee past its ceiling = %v, want %v", err,
			evmsweep.ErrTokenLegAboveItsCeiling)
	}
	if got := attempts(); got != claimed {
		t.Fatalf("the waiting leg's attempts moved from %d to %d", claimed, got)
	}
	for _, table := range []string{
		"evm_sweep_signed_transaction_intents", "evm_sweep_nonce_allocations", "evm_sweep_broadcast_attempts",
	} {
		if got := sweepScalar(t, fixture.db, "SELECT count(*) FROM "+table+" WHERE evm_sweep_leg_execution_id = ?",
			lease.ExecutionID); got != 0 {
			t.Fatalf("the waiting leg left %d rows in %s", got, table)
		}
	}
	observation.HeadBaseFeeAtomic = new(big.Int).Set(ceiling)
	if attempt, err := fixture.store.PrepareSignedAttempt(t.Context(), *lease, observation); err != nil ||
		attempt == nil || attempt.TxHash == "" {
		t.Fatalf("the waiting leg at its ceiling: attempt=%v err=%v; want it signed", attempt, err)
	}
}
