package repositories_test

import (
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"fiatless/internal/evmsweep"
)

// TestAnUnpreparableTokenLegGivesItsFeeHoldBack is the acceptance case for
// migration 112 and R4's terminalization clause.
//
// # What was wrong
//
// An EVM sweep fee reservation could leave 'active' only by SUCCEEDING. Settlement
// consumes it, and Tron's expired-unsent exit releases it but is Tron-only,
// because its proof reads an expiration from inside the signed bytes and an EVM
// transaction has none.
//
// So a token leg that could never be prepared held its hold forever. That is not
// just a stuck row. An active hold feeds the customer's available-balance
// projection and the outbound solvency gate, AND active_evm_address_lanes unions
// active sweep reservations while validate_new_evm_sweep_fee_reservation refuses a
// new reservation whenever that view names the address — so the address became
// unsweepable for every asset, deferred on every tick, forever, looking exactly
// like ordinary contention.
//
// # How this reaches it
//
// Through the real lane, not by hand-writing an exhausted row. A two-leg plan's
// top-up is settled by the production path, the token leg is then claimed and
// prepared repeatedly, and each claim burns one of the execution's preparation
// attempts until the claim query stops returning it.
//
// The reason preparation keeps failing is the tokens no longer being there. That is
// a real state for a system-controlled deposit wallet: USDC and USDT can both
// freeze or burn a balance, and a reorg of the funding deposit produces the same
// reading. Whatever caused it, the leg can never satisfy
// validateDependentTokenLegEvidence again, which is the definition of unpreparable.
func TestAnUnpreparableTokenLegGivesItsFeeHoldBack(t *testing.T) {
	fixture := newTwoLegSigningFixture(t)
	settleTwoLegGasTopUp(t, fixture)
	ageTwoLegPlanEvidence(t, fixture, 10*time.Minute)
	networks := []uuid.UUID{fixture.asset.BlockchainID}

	// The tokens are gone; the top-up's gas is still there and still spent.
	drained := &fakeERC20BalanceNode{
		chainID:       big.NewInt(8453),
		tokenBalance:  big.NewInt(0),
		nativeBalance: new(big.Int).SetUint64(1_000_000_000_000_000_000),
	}

	executionID := driveTokenLegToItsAttemptCeiling(
		t, fixture, drained, networks, big.NewInt(0),
	)

	// THE WEDGE, before the fix runs: the leg is unclaimable, and the hold is still
	// active. Without both of these the assertions afterwards prove nothing.
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_leg_executions
		 WHERE id = ? AND status = 'signing' AND attempt_count >= max_attempts
	`, executionID); got != 1 {
		var status string
		var count, ceiling int
		fixture.db.Raw(`
			SELECT status, attempt_count, max_attempts
			  FROM evm_sweep_leg_executions WHERE id = ?`,
			executionID).Row().Scan(&status, &count, &ceiling)
		t.Fatalf("the exhausted leg is not signing-at-its-ceiling; it is status=%s "+
			"attempt_count=%d max_attempts=%d", status, count, ceiling)
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_fee_reservations AS reservation
		  JOIN evm_sweep_items AS item ON item.id = reservation.evm_sweep_item_id
		 WHERE item.id = ? AND reservation.status = 'active' AND item.status = 'reserved'
	`, fixture.item.ID); got != 1 {
		t.Fatal("the hold was already not active before the exit ran, so this test " +
			"is not measuring the exit")
	}

	// THE EXIT.
	released, err := evmsweep.TerminaliseExhaustedPreparation(
		t.Context(), fixture.db, "unpreparable-token-worker", networks,
	)
	if err != nil {
		t.Fatalf("terminalise the unpreparable token leg: %v", err)
	}
	if released != executionID {
		t.Fatalf("terminalised %s, want the exhausted leg %s", released, executionID)
	}

	// All three rows, each carrying the reason code that ties it to the proof.
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_leg_executions
		 WHERE id = ? AND status = 'operator_attention'
		   AND attention_reason_code = 'preparation_attempts_exhausted'
		   AND attention_requested_at IS NOT NULL
		   AND lease_owner IS NULL AND lease_acquired_at IS NULL
		   AND lease_expires_at IS NULL
	`, executionID); got != 1 {
		t.Fatal("the exhausted execution was not escalated to operator attention " +
			"with its own reason code")
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_items
		 WHERE id = ? AND status = 'skipped'
		   AND skip_reason_code = 'preparation_attempts_exhausted'
	`, fixture.item.ID); got != 1 {
		t.Fatal("the item is not skipped with its own reason code")
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE evm_sweep_item_id = ? AND status = 'released'
		   AND release_reason_code = 'preparation_attempts_exhausted'
		   AND released_by = 'unpreparable-token-worker'
		   AND terminal_at IS NOT NULL
	`, fixture.item.ID); got != 1 {
		t.Fatal("the fee hold was not released, so the customer's available balance " +
			"stays understated and outbound solvency headroom stays consumed")
	}

	// The load-bearing consequence, and the one no row-status assertion covers: the
	// ADDRESS LANE is free again, so a later round can sweep this address at all.
	// A released hold that still named the address in active_evm_address_lanes
	// would leave the address unsweepable while looking repaired.
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM active_evm_address_lanes AS lane
		 WHERE lane.blockchain_id = ? AND lane.address = (
		     SELECT source_address FROM evm_sweep_items WHERE id = ?
		 )
	`, fixture.asset.BlockchainID, fixture.item.ID); got != 0 {
		t.Fatalf("the address is still named by %d active lanes after the hold was "+
			"released; every later sweep of it, for any asset, is refused with "+
			"ErrAddressLaneBusy on every tick", got)
	}

	// And the top-up's own settlement is untouched. Releasing a hold must not
	// unwind money that really was spent: the hold is a reservation, the network
	// fee is a posting, and only the reservation is being given back.
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_leg_executions
		 WHERE evm_sweep_item_id = ? AND kind = 'gas_top_up' AND status = 'settled'
	`, fixture.item.ID); got != 1 {
		t.Fatal("the settled gas top-up was disturbed by releasing the hold")
	}
}

// driveTokenLegToItsAttemptCeiling burns a two-leg plan's token leg down to its
// preparation ceiling through the REAL lane, and returns that execution's id.
//
// The loop matters more than it looks. ClaimPreparation moves the execution to
// 'signing', and a failed PrepareSignedAttempt leaves it there with its lease
// released — so the next attempt is only possible once that lease EXPIRES, which
// is why the lease here is short and the loop waits for it. Backdating
// lease_expires_at instead would be faster and would test a state production
// cannot reach, and the schema fences it anyway.
func driveTokenLegToItsAttemptCeiling(
	t *testing.T,
	fixture twoLegSigningFixture,
	node *fakeERC20BalanceNode,
	networks []uuid.UUID,
	headBaseFee *big.Int,
) uuid.UUID {
	t.Helper()
	const lease = 60 * time.Millisecond
	var executionID uuid.UUID
	for attempt := 0; attempt < 40; attempt++ {
		claimed, err := fixture.store.ClaimPreparation(
			t.Context(), "unpreparable-token-worker", lease, networks,
		)
		if err != nil || claimed == nil {
			break
		}
		executionID = claimed.ExecutionID
		if _, _, err := fixture.erc20ObservationFixture.store.ObserveERC20Balances(
			t.Context(), fixture.item.ID,
			erc20ObservationNetwork(
				t, fixture.erc20ObservationFixture, "unpreparable-token-rpc", node,
			),
		); err != nil {
			t.Fatalf("attempt %d: re-observe the drained source: %v", attempt, err)
		}
		observation := currentReferenceNonceObservation(t, fixture, *claimed, 0)
		observation.HeadBaseFeeAtomic = headBaseFee
		if _, err := fixture.store.PrepareSignedAttempt(
			t.Context(), *claimed, observation,
		); err == nil {
			t.Fatalf("attempt %d: the token leg signed although it must be refused",
				attempt)
		}
		// Let the lease lapse so the reclaim arm can take it and burn the next
		// attempt, which is exactly what a second worker tick does.
		time.Sleep(lease + 20*time.Millisecond)
	}
	if executionID == uuid.Nil {
		t.Fatal("the token leg was never claimable, so nothing was exhausted and " +
			"nothing below proves anything about the exit")
	}
	return executionID
}

// TestTheUnpreparableExitRefusesAMismatchedReasonCode proves the pinning in
// migration 112 is real rather than decorative.
//
// Migration 71's rule is that a released hold must always be traceable to the proof
// that justified it, which is why each skip arm pins its OWN reason code. If the
// exhausted-preparation arm accepted 'expired_unsent', either arm could launder the
// other's evidence — and on EVM the expired-unsent proof can never legitimately
// exist at all, so that laundering would be the whole exit.
func TestTheUnpreparableExitRefusesAMismatchedReasonCode(t *testing.T) {
	fixture := newTwoLegSigningFixture(t)
	settleTwoLegGasTopUp(t, fixture)
	ageTwoLegPlanEvidence(t, fixture, 10*time.Minute)
	networks := []uuid.UUID{fixture.asset.BlockchainID}
	drained := &fakeERC20BalanceNode{
		chainID:       big.NewInt(8453),
		tokenBalance:  big.NewInt(0),
		nativeBalance: new(big.Int).SetUint64(1_000_000_000_000_000_000),
	}
	executionID := driveTokenLegToItsAttemptCeiling(
		t, fixture, drained, networks, big.NewInt(0),
	)

	// The exit's own first write, made here so the proof exists and only the
	// reason code is in question.
	if err := fixture.db.Exec(`
		UPDATE evm_sweep_leg_executions
		   SET status = 'operator_attention',
		       attention_reason_code = 'preparation_attempts_exhausted',
		       attention_requested_at = clock_timestamp(),
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'signing'
	`, executionID).Error; err != nil {
		t.Fatalf("escalate the exhausted execution: %v", err)
	}

	err := fixture.db.Exec(`
		UPDATE evm_sweep_items
		   SET status = 'skipped', skip_reason_code = 'expired_unsent',
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'reserved'
	`, fixture.item.ID).Error
	if err == nil {
		t.Fatal("an exhausted-preparation proof admitted the expired_unsent reason " +
			"code; the two arms can then launder each other's evidence, and on EVM " +
			"the expired_unsent proof can never legitimately exist")
	}
	if !strings.Contains(err.Error(), "preparation_attempts_exhausted reason code") {
		t.Fatalf("refused with %q, want the reason-code refusal: any other refusal "+
			"means the pinning was never reached", err)
	}
}
