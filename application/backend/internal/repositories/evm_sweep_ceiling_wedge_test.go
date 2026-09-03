package repositories_test

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"fiatless/internal/evmsweep"

	"github.com/google/uuid"
)

// TestTwoLegSweepTokenLegIsNotSignedAboveItsFeeCeiling is the acceptance test
// for docs/V1-SIMPLIFICATION-BRIEF.md section 5 P1 item 10, the two-leg
// ceiling wedge.
//
// # What was broken
//
// The dependent token leg is prepared minutes after its plan was quoted, so its
// evidence is re-proved from a fresh balance observation
// (validateDependentTokenLegEvidence) -- but nothing compared the leg's
// ceiling, max_fee_per_gas, against the base fee the chain charges NOW. The
// comment on that function said a risen base fee was fine: the node would
// refuse the send and "the expired-unsent reaper" would release the hold. It
// cannot. An EVM transaction has no expiration, so
// protect_evm_sweep_leg_execution refuses `expired_unsent` for any
// nonce-bearing leg, and the exhausted-preparation exit requires that nothing
// was signed. A base fee that rose through the ceiling between the top-up and
// the token leg therefore produced signed bytes no node would take, a
// reconciliation case that re-sent them until its attempts ran out, and an
// operator_attention row beside an ACTIVE hold: the address unsweepable for
// every asset, the treasury's gas spent, nothing released.
//
// # What replaces it
//
// The worker already reads the head header for the pending nonce; its base fee
// now travels with the observation, and PrepareSignedAttempt refuses to sign a
// dependent leg the chain has moved past. A refusal burns a preparation
// attempt, not bytes, so the ordinary exhausted-preparation exit ends the plan
// and a later session re-plans the address at today's prices.
func TestTwoLegSweepTokenLegIsNotSignedAboveItsFeeCeiling(t *testing.T) {
	fixture := newTwoLegSigningFixture(t)
	settleTwoLegGasTopUp(t, fixture)
	ageTwoLegPlanEvidence(t, fixture, 10*time.Minute)
	networks := []uuid.UUID{fixture.asset.BlockchainID}

	// The fresh reading the dependent leg requires: the top-up landed and the
	// tokens are still there. Every refusal below is for ONE reason only.
	observeFundedTwoLegSource(t, fixture)
	lease, err := fixture.store.ClaimPreparation(
		t.Context(), "ceiling-wedge-worker", time.Minute, networks,
	)
	if err != nil || lease == nil || lease.Kind != "token_transfer" {
		t.Fatalf("claim the token leg: lease=%+v err=%v", lease, err)
	}
	ceiling := twoLegLegFeeCeiling(t, fixture, "token_transfer")

	// The chain moved one wei past the ceiling between the top-up and the token
	// leg. Not signed, not allocated: the leg burns an attempt, not bytes.
	observation := currentReferenceNonceObservation(t, fixture, *lease, 0)
	observation.HeadBaseFeeAtomic = new(big.Int).Add(ceiling, big.NewInt(1))
	if _, err := fixture.store.PrepareSignedAttempt(
		t.Context(), *lease, observation,
	); !errors.Is(err, evmsweep.ErrExecutionConflict) {
		t.Fatalf("the token leg signed against a base fee above its ceiling: %v", err)
	}
	// And a worker that could not read the head has no evidence either way.
	observation.HeadBaseFeeAtomic = nil
	if _, err := fixture.store.PrepareSignedAttempt(
		t.Context(), *lease, observation,
	); !errors.Is(err, evmsweep.ErrExecutionConflict) {
		t.Fatalf("the token leg signed with no base fee reading at all: %v", err)
	}
	for _, table := range []string{
		"evm_sweep_signed_transaction_intents", "evm_sweep_nonce_allocations",
	} {
		if got := sweepScalar(t, fixture.db,
			"SELECT count(*) FROM "+table+" WHERE evm_sweep_leg_execution_id = ?",
			lease.ExecutionID,
		); got != 0 {
			t.Fatalf("a refused token leg left %d rows in %s", got, table)
		}
	}

	// Exactly AT the ceiling the node still admits the bytes, so the bound is
	// inclusive -- and the refusals above were the ceiling, nothing else.
	observation.HeadBaseFeeAtomic = new(big.Int).Set(ceiling)
	attempt, err := fixture.store.PrepareSignedAttempt(t.Context(), *lease, observation)
	if err != nil || attempt == nil || attempt.TxHash == "" {
		t.Fatalf("the token leg refused to sign at its own ceiling: attempt=%v err=%v",
			attempt, err)
	}
}

// TestATokenLegTheChainMovedPastGivesItsFeeHoldBack is the recovery half: the
// refusal above is only worth having if it ends somewhere. Driven through the
// real lane to the attempt ceiling with the base fee held above the leg's
// ceiling, the exhausted-preparation exit releases the hold and skips the item.
func TestATokenLegTheChainMovedPastGivesItsFeeHoldBack(t *testing.T) {
	fixture := newTwoLegSigningFixture(t)
	settleTwoLegGasTopUp(t, fixture)
	ageTwoLegPlanEvidence(t, fixture, 10*time.Minute)
	networks := []uuid.UUID{fixture.asset.BlockchainID}

	funded := &fakeERC20BalanceNode{
		chainID:       big.NewInt(8453),
		tokenBalance:  big.NewInt(2_000_000),
		nativeBalance: new(big.Int).SetUint64(1_000_000_000_000_000_000),
	}
	above := new(big.Int).Add(
		twoLegLegFeeCeiling(t, fixture, "token_transfer"), big.NewInt(1),
	)
	executionID := driveTokenLegToItsAttemptCeiling(t, fixture, funded, networks, above)

	released, err := evmsweep.TerminaliseExhaustedPreparation(
		t.Context(), fixture.db, "ceiling-wedge-worker", networks,
	)
	if err != nil {
		t.Fatalf("terminalise the leg the chain moved past: %v", err)
	}
	if released != executionID {
		t.Fatalf("terminalised %s, want %s", released, executionID)
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE evm_sweep_item_id = ? AND status = 'released'
		   AND release_reason_code = 'preparation_attempts_exhausted'
	`, fixture.item.ID); got != 1 {
		t.Fatal("the fee hold was not released")
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_items
		 WHERE id = ? AND status = 'skipped'
		   AND skip_reason_code = 'preparation_attempts_exhausted'
	`, fixture.item.ID); got != 1 {
		t.Fatal("the item did not leave the lane skipped")
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM active_evm_address_lanes AS lane
		 WHERE lane.blockchain_id = ? AND lane.address = (
		     SELECT source_address FROM evm_sweep_items WHERE id = ?
		 )
	`, fixture.asset.BlockchainID, fixture.item.ID); got != 0 {
		t.Fatalf("the address is still named by %d active lanes", got)
	}
}

// TestAnIdleUnpreparableTickIsNotAnError pins the "nothing to release" answer
// of the EVM unpreparable loop. ErrNoExhaustedPreparation was not among the
// sentinels normalizeExecutionError preserves, so every idle tick reported
// ErrExecutionConflict: a healthy lane that failed every poll.
func TestAnIdleUnpreparableTickIsNotAnError(t *testing.T) {
	fixture := newTwoLegSigningFixture(t)
	worker := newSweepWorkerOverNode(
		t, fixture.db, fixture.asset, &unobservableSweepNode{}, fixture.resolver,
	)
	if err := worker.ReleaseUnpreparableSweeps(context.Background()); err != nil {
		t.Fatalf("an idle unpreparable tick = %v, want nil", err)
	}
}

// observeFundedTwoLegSource writes the fresh observation a dependent token leg
// needs: top-up delivered, tokens present.
func observeFundedTwoLegSource(t *testing.T, fixture twoLegSigningFixture) {
	t.Helper()
	funded := &fakeERC20BalanceNode{
		chainID:       big.NewInt(8453),
		tokenBalance:  big.NewInt(2_000_000),
		nativeBalance: new(big.Int).SetUint64(1_000_000_000_000_000_000),
	}
	if _, _, err := fixture.erc20ObservationFixture.store.ObserveERC20Balances(
		t.Context(), fixture.item.ID,
		erc20ObservationNetwork(
			t, fixture.erc20ObservationFixture, "ceiling-wedge-rpc", funded,
		),
	); err != nil {
		t.Fatalf("re-observe the funded source: %v", err)
	}
}

// twoLegLegFeeCeiling reads the number the node compares against the base fee:
// max_fee_per_gas for an EIP-1559 leg, gas_price for a legacy one.
func twoLegLegFeeCeiling(
	t *testing.T,
	fixture twoLegSigningFixture,
	kind string,
) *big.Int {
	t.Helper()
	var text string
	result := fixture.db.Raw(`
		SELECT CASE leg.fee_mode
		         WHEN 'eip1559' THEN leg.max_fee_per_gas_atomic
		         ELSE leg.legacy_gas_price_atomic
		       END::text
		  FROM evm_sweep_erc20_plan_legs AS leg
		 WHERE leg.erc20_plan_id = ? AND leg.kind = ?
	`, fixture.planID, kind).Scan(&text)
	if result.Error != nil || result.RowsAffected != 1 || text == "" {
		t.Fatalf("read the %s leg's fee ceiling: rows=%d err=%v",
			kind, result.RowsAffected, result.Error)
	}
	ceiling, ok := new(big.Int).SetString(text, 10)
	if !ok || ceiling.Sign() <= 0 {
		t.Fatalf("the %s leg's fee ceiling %q is not a positive integer", kind, text)
	}
	return ceiling
}
