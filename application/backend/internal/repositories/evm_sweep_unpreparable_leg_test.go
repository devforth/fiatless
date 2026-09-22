package repositories_test

import (
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"fiatless/internal/evmsweep"
)

// Without this exit an unpreparable leg's hold stays active and its address is unsweepable for every asset.
func TestAnUnpreparableTokenLegGivesItsFeeHoldBack(t *testing.T) {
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

	// Precondition: the leg is unclaimable and the hold still active, or the assertions below prove nothing.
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

	released, err := evmsweep.TerminaliseExhaustedPreparation(
		t.Context(), fixture.db, "unpreparable-token-worker", networks,
	)
	if err != nil {
		t.Fatalf("terminalise the unpreparable token leg: %v", err)
	}
	if released != executionID {
		t.Fatalf("terminalised %s, want the exhausted leg %s", released, executionID)
	}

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

	// Row statuses alone would miss a hold still naming the address here: unsweepable while looking repaired.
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

	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_leg_executions
		 WHERE evm_sweep_item_id = ? AND kind = 'gas_top_up' AND status = 'settled'
	`, fixture.item.ID); got != 1 {
		t.Fatal("the settled gas top-up was disturbed by releasing the hold")
	}
}

// Waits out each short lease: backdating lease_expires_at is schema-fenced and unreachable in production.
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
		time.Sleep(lease + 20*time.Millisecond)
	}
	if executionID == uuid.Nil {
		t.Fatal("the token leg was never claimable, so nothing was exhausted and " +
			"nothing below proves anything about the exit")
	}
	return executionID
}

// Each release arm pins its own reason code, so one arm cannot launder the other's evidence.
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

	// The exit's own first write, so only the reason code is in question.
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
