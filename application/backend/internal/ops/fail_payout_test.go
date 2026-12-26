package ops

import (
	"context"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/quarantine"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const failPayoutReason = "the token was delisted, so this payout can never be paid"

// A queued payout of the network's native asset, requested age ago by the database's clock.
func seedQueuedPayout(t *testing.T, db *gorm.DB, blockchainID, assetID uuid.UUID, age time.Duration) uuid.UUID {
	t.Helper()
	id := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, amount,
			destination_type, destination_address, fee_policy, status, requested_by, created_at, external_id
		) VALUES (?, ?, ?, 1.5, 'address', 'TQ5NMqJjhpQGK7YJbESKtNCo86PJ89ujio',
		          'normal', 'queued', 'fail-payout-test', now() - make_interval(secs => ?), gen_random_uuid()::text)`,
		id, blockchainID, assetID, age.Seconds())
	return id
}

// As the lane does: the same failure, times in a row.
func failPayoutClaims(t *testing.T, db *gorm.DB, blockchainID, withdrawalID uuid.UUID, times int) {
	t.Helper()
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		for range times {
			if err := quarantine.Fail(runtime, quarantine.Item{
				Lane: quarantine.Payout, ID: withdrawalID, BlockchainID: blockchainID,
			}, "withdrawal_not_admitted_for_signing"); err != nil {
				t.Fatal(err)
			}
		}
	})
}

func failPayoutAsRuntime(t *testing.T, db *gorm.DB, request FailPayoutRequest) (FailedPayout, error) {
	t.Helper()
	var (
		failed FailedPayout
		err    error
	)
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		failed, err = FailPayout(context.Background(), runtime, request)
	})
	return failed, err
}

// The console's button "It was not paid", and its row.
func failRequest(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID, notPaidBy ...string) FailPayoutRequest {
	t.Helper()
	return FailPayoutRequest{WithdrawalID: withdrawalID, CheckedNotPaid: true, NotPaidBy: notPaidBy,
		ConsoleDoor: consoleDoor(t, db, failPayoutConsoleAction, "withdrawal", withdrawalID.String(), map[string]any{
			"reason": failPayoutReason, "checked_not_paid": true, "not_paid_by": append([]string{}, notPaidBy...)})}
}

// status/failure/retryable/completed, the failed events, the door's audit rows and the payout's set-aside case.
func payoutAfterDoor(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) string {
	t.Helper()
	var state string
	if err := db.Raw(`
		SELECT w.status || '/' || COALESCE(w.failure_code, '-') ||
		       '/' || (w.completed_at IS NOT NULL)::text ||
		       ' events=' || (SELECT count(*) FROM outbox_events AS event
		                       WHERE event.aggregate_id = w.id::text AND event.event_type = 'payout.failed'
		                         AND event.payload -> 'failure' ->> 'code' = ?) ||
		       ' audits=' || (SELECT count(*) FROM audit_events AS audit
		                       WHERE audit.action = 'withdrawal.failed_by_operator' AND audit.target_id = w.id::text) ||
		       ' case=' || COALESCE((SELECT max(CASE WHEN quarantined_at IS NULL THEN 'counting' ELSE 'operator_attention' END) FROM lane_item_quarantine
		                                WHERE item_id = w.id), 'none')
		  FROM withdrawals AS w WHERE w.id = ?`, OperatorFailedCode, withdrawalID).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	return state
}

// Before, a payout its lane set aside for good waited with its case open, and only Retry existed: back into the same
// failure. Now a person fails it by name.
func TestThePayoutDoorFailsAPayoutItsLaneSetAside(t *testing.T) {
	db := testutilDB(t)
	network, asset := seedTronNetwork(t, db)
	payout := seedQueuedPayout(t, db, network, asset, 0)

	failPayoutClaims(t, db, network, payout, quarantine.Threshold-1)
	_, err := failPayoutAsRuntime(t, db, failRequest(t, db, payout))
	requireDoorRefusal(t, err, FailPayoutInItsLane)
	if got := payoutAfterDoor(t, db, payout); got != "queued/-/false events=0 audits=0 case=counting" {
		t.Fatalf("a payout still counting is %s after the refused door", got)
	}

	failPayoutClaims(t, db, network, payout, 1)
	failed, err := failPayoutAsRuntime(t, db, failRequest(t, db, payout))
	if err != nil {
		t.Fatalf("fail the set-aside payout: %v", err)
	}
	if failed.Status != "failed" || failed.ReleasedHolds != 0 || failed.By != "owner@example.test" ||
		failed.NetworkID != network || failed.AuditEventID == uuid.Nil {
		t.Fatalf("the door answered %+v", failed)
	}
	if got := payoutAfterDoor(t, db, payout); got != "failed/failed_by_operator/true events=1 audits=1 case=none" {
		t.Fatalf("the failed payout is %s", got)
	}
	var actor string
	if err := db.Raw(`SELECT actor_id FROM audit_events WHERE id = ?`, failed.AuditEventID).Scan(&actor).Error; err != nil ||
		actor != "owner@example.test" {
		t.Fatalf("the audit names %q (%v), want the person", actor, err)
	}

	_, err = failPayoutAsRuntime(t, db, failRequest(t, db, payout))
	requireDoorRefusal(t, err, PayoutEnded)
	if got := payoutAfterDoor(t, db, payout); got != "failed/failed_by_operator/true events=1 audits=1 case=none" {
		t.Fatalf("a second use changed the payout to %s", got)
	}
}

// A payout no lane sets aside, such as one deferred with its attempt refunded every cycle, qualifies by its wait.
func TestThePayoutDoorFailsAPayoutQueuedPastTheBound(t *testing.T) {
	db := testutilDB(t)
	network, asset := seedTronNetwork(t, db)
	// An hour, as the runbook, the API reference and the console say.
	overdue := seedQueuedPayout(t, db, network, asset, 61*time.Minute)
	waiting := seedQueuedPayout(t, db, network, asset, 59*time.Minute)

	_, err := failPayoutAsRuntime(t, db, failRequest(t, db, waiting))
	requireDoorRefusal(t, err, FailPayoutInItsLane)
	if got := payoutAfterDoor(t, db, waiting); got != "queued/-/false events=0 audits=0 case=none" {
		t.Fatalf("a payout inside the bound is %s after the refused door", got)
	}
	if _, err := failPayoutAsRuntime(t, db, failRequest(t, db, overdue)); err != nil {
		t.Fatalf("fail the overdue payout: %v", err)
	}
	if got := payoutAfterDoor(t, db, overdue); got != "failed/failed_by_operator/true events=1 audits=1 case=none" {
		t.Fatalf("the overdue payout is %s", got)
	}
}

// A reorg can take back the transaction that spent a Bitcoin payout's coins between the door's two reads.
func TestAPayoutWhoseCoinsNothingSpendsAnyMoreIsNotFailed(t *testing.T) {
	db := testutilDB(t)
	network, _ := seedTronNetwork(t, db)
	reservation := uuid.New()
	_, err := stuckPayout{ID: uuid.New(), BlockchainID: network, Reservation: &reservation}.proofOfDeath(db)
	requireDoorRefusal(t, err, PayoutSendMayLand)
}

// The lane claimed the payout and its worker died before signing; the real RequeueStrandedClaims puts it back now.
func requeueAfterADeadClaim(t *testing.T, db *gorm.DB, network, payout uuid.UUID) {
	t.Helper()
	testutil.MustExec(t, db, `
		UPDATE withdrawals
		   SET status = 'signing', next_attempt_at = NULL, lease_owner = 'tron-worker-that-died',
		       lease_acquired_at = clock_timestamp() - interval '3 minutes',
		       lease_expires_at = clock_timestamp() - interval '1 minute',
		       lease_fencing_token = lease_fencing_token + 1, attempt_count = attempt_count + 1,
		       last_attempt_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'queued'`, payout)
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		lane, err := outbound.NewStore(runtime, outbound.Lane{
			Name: "Tron", Namespace: "tron", Protocol: "tron",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := lane.RequeueStrandedClaims(context.Background(), []uuid.UUID{network}); err != nil {
			t.Fatalf("requeue the stranded claim: %v", err)
		}
	})
}

// The hour runs from the request, as the runbook says: a requeue does not restart it, or a payout its lane puts back
// on every claim would never qualify.
func TestTheFailPayoutHourCountsFromTheRequestNotTheLastRequeue(t *testing.T) {
	db := testutilDB(t)
	network, asset := seedTronNetwork(t, db)
	young := seedQueuedPayout(t, db, network, asset, 30*time.Minute)
	requeueAfterADeadClaim(t, db, network, young)
	_, err := failPayoutAsRuntime(t, db, failRequest(t, db, young))
	requireDoorRefusal(t, err, FailPayoutInItsLane)

	old := seedQueuedPayout(t, db, network, asset, 2*time.Hour)
	requeueAfterADeadClaim(t, db, network, old)
	var requeued bool
	if err := db.Raw(`SELECT status = 'queued' AND last_error_at > clock_timestamp() - interval '1 minute'
		FROM withdrawals WHERE id = ?`, old).Scan(&requeued).Error; err != nil || !requeued {
		t.Fatalf("premise: the old payout was not just requeued (%v)", err)
	}
	if _, err := failPayoutAsRuntime(t, db, failRequest(t, db, old)); err != nil {
		t.Fatalf("door: %v", err)
	}
	if got := payoutAfterDoor(t, db, old); got != "failed/failed_by_operator/true events=1 audits=1 case=none" {
		t.Fatalf("after the door: %s", got)
	}
	var since bool
	if err := db.Raw(`SELECT (audit.metadata ->> 'queued_since')::timestamptz = payout.created_at
		FROM audit_events AS audit JOIN withdrawals AS payout ON payout.id::text = audit.target_id
		WHERE audit.action = ? AND payout.id = ?`, failPayoutAuditAction, old).Scan(&since).Error; err != nil || !since {
		t.Fatalf("the audit row's queued_since is not the request's time (%v)", err)
	}
}
