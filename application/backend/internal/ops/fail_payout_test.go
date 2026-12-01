package ops

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"fiatless/internal/outbound"
	"fiatless/internal/quarantine"
	"fiatless/internal/testutil"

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
			id, blockchain_id, chain_asset_id, allowlist_revision, amount, raw_amount,
			destination_type, destination_address, fee_policy, status, requested_by, created_at, external_id
		) VALUES (?, ?, ?, 1, 1.5, '1.5', 'address', 'TQ5NMqJjhpQGK7YJbESKtNCo86PJ89ujio',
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

func cliFailPayout(withdrawalID uuid.UUID) FailPayoutRequest {
	return FailPayoutRequest{WithdrawalID: withdrawalID, Operator: "alice@example.com", Reason: failPayoutReason}
}

func requireFailPayoutRefusal(t *testing.T, err error, code string) {
	t.Helper()
	var refusal *FailPayoutRefusal
	if !errors.As(err, &refusal) || refusal.Code != code {
		t.Fatalf("door = %v, want the %s refusal", err, code)
	}
}

// status/failure/retryable/completed, the failed events, the door's audit rows and the payout's set-aside case.
func payoutAfterDoor(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) string {
	t.Helper()
	var state string
	if err := db.Raw(`
		SELECT w.status || '/' || COALESCE(w.failure_code, '-') || '/' || COALESCE(w.failure_retryable::text, '-') ||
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
	_, err := failPayoutAsRuntime(t, db, cliFailPayout(payout))
	requireFailPayoutRefusal(t, err, FailPayoutInItsLane)
	if got := payoutAfterDoor(t, db, payout); got != "queued/-/-/false events=0 audits=0 case=counting" {
		t.Fatalf("a payout still counting is %s after the refused door", got)
	}

	failPayoutClaims(t, db, network, payout, 1)
	failed, err := failPayoutAsRuntime(t, db, cliFailPayout(payout))
	if err != nil {
		t.Fatalf("fail the set-aside payout: %v", err)
	}
	if failed.Status != "failed" || failed.FailureCode != OperatorFailedCode || !failed.SetAside ||
		failed.ReleasedHolds != 0 || failed.FailedBy != "alice@example.com" || failed.NetworkID != network ||
		failed.AuditEventID == uuid.Nil {
		t.Fatalf("the door answered %+v", failed)
	}
	if got := payoutAfterDoor(t, db, payout); got != "failed/failed_by_operator/false/true events=1 audits=1 case=none" {
		t.Fatalf("the failed payout is %s", got)
	}
	var actor string
	if err := db.Raw(`SELECT actor_id FROM audit_events WHERE id = ?`, failed.AuditEventID).Scan(&actor).Error; err != nil ||
		actor != "alice@example.com" {
		t.Fatalf("the audit names %q (%v), want the operator", actor, err)
	}

	_, err = failPayoutAsRuntime(t, db, cliFailPayout(payout))
	requireFailPayoutRefusal(t, err, FailPayoutNotQueued)
	if got := payoutAfterDoor(t, db, payout); got != "failed/failed_by_operator/false/true events=1 audits=1 case=none" {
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

	_, err := failPayoutAsRuntime(t, db, cliFailPayout(waiting))
	requireFailPayoutRefusal(t, err, FailPayoutInItsLane)
	if got := payoutAfterDoor(t, db, waiting); got != "queued/-/-/false events=0 audits=0 case=none" {
		t.Fatalf("a payout inside the bound is %s after the refused door", got)
	}
	failed, err := failPayoutAsRuntime(t, db, cliFailPayout(overdue))
	if err != nil || failed.SetAside {
		t.Fatalf("fail the overdue payout = %+v, %v", failed, err)
	}
	if got := payoutAfterDoor(t, db, overdue); got != "failed/failed_by_operator/false/true events=1 audits=1 case=none" {
		t.Fatalf("the overdue payout is %s", got)
	}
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
	_, err := failPayoutAsRuntime(t, db, cliFailPayout(young))
	requireFailPayoutRefusal(t, err, FailPayoutInItsLane)

	old := seedQueuedPayout(t, db, network, asset, 2*time.Hour)
	requeueAfterADeadClaim(t, db, network, old)
	var requeued bool
	if err := db.Raw(`SELECT status = 'queued' AND last_error_at > clock_timestamp() - interval '1 minute'
		FROM withdrawals WHERE id = ?`, old).Scan(&requeued).Error; err != nil || !requeued {
		t.Fatalf("premise: the old payout was not just requeued (%v)", err)
	}
	failed, err := failPayoutAsRuntime(t, db, cliFailPayout(old))
	if err != nil {
		t.Fatalf("door: %v", err)
	}
	if got := payoutAfterDoor(t, db, old); got != "failed/failed_by_operator/false/true events=1 audits=1 case=none" {
		t.Fatalf("after the door: %s", got)
	}
	var created time.Time
	if err := db.Raw(`SELECT created_at FROM withdrawals WHERE id = ?`, old).Scan(&created).Error; err != nil ||
		!failed.QueuedSince.Equal(created.UTC()) {
		t.Fatalf("the answer's queued_since = %s, want the request time %s (%v)", failed.QueuedSince, created, err)
	}
}

// A payout its lane holds is not the door's: the lane, its case or its proof decides what it signed.
func TestThePayoutDoorRefusesAPayoutThatIsNotQueued(t *testing.T) {
	db := testutilDB(t)
	signing := seedPendingCase(t, db)
	failPayoutClaims(t, db, signing.BlockchainID, signing.WithdrawalID, quarantine.Threshold)
	_, err := failPayoutAsRuntime(t, db, cliFailPayout(signing.WithdrawalID))
	requireFailPayoutRefusal(t, err, FailPayoutNotQueued)
	var state string
	if err := db.Raw(`SELECT status FROM withdrawals WHERE id = ?`, signing.WithdrawalID).Scan(&state).Error; err != nil ||
		state != "signing" {
		t.Fatalf("the signing payout is %s (%v)", state, err)
	}
}

// The spent-coins doors are Bitcoin's: on another family's payout they said to wait for a claim, which never comes.
func TestTheSpentCoinsDoorsRefuseAPayoutOfAnotherFamilyByName(t *testing.T) {
	db := testutilDB(t)
	network, asset := seedTronNetwork(t, db)
	payout := seedQueuedPayout(t, db, network, asset, 0)
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		_, failErr := FailSpentPayout(context.Background(), runtime, FailSpentPayoutRequest{
			WithdrawalID: payout, SpenderIsNotThisPayout: true, Operator: "alice@example.com", Reason: failPayoutReason})
		_, settleErr := SettleSpentPayout(context.Background(), runtime, SettleSpentPayoutRequest{
			WithdrawalID: payout, SpenderIsThisPayout: true, Operator: "alice@example.com", Reason: failPayoutReason})
		for door, err := range map[string]error{"fail-spent-payout": failErr, "settle-spent-payout": settleErr} {
			var refusal *SpentPayoutRefusal
			if !errors.As(err, &refusal) || refusal.Code != SpentPayoutNotBitcoin ||
				!strings.Contains(refusal.Message, "end Bitcoin payouts, and this one is on reconciliation resolution test") {
				t.Errorf("%s on a Tron payout = %v, want %s naming its network", door, err, SpentPayoutNotBitcoin)
			}
		}
	})
	if got := payoutAfterDoor(t, db, payout); got != "queued/-/-/false events=0 audits=0 case=none" {
		t.Fatalf("the refused doors left the payout %s", got)
	}
}

// The console's door names the person in its own audit row; the backend fails only the decision that row records.
func TestThePayoutDoorTakesThePersonFromTheConsoleAuditRow(t *testing.T) {
	db := testutilDB(t)
	network, asset := seedTronNetwork(t, db)
	payout := seedQueuedPayout(t, db, network, asset, 0)
	failPayoutClaims(t, db, network, payout, quarantine.Threshold)
	consoleRow := func(action string, target uuid.UUID, reason string, age time.Duration) uuid.UUID {
		id := uuid.New()
		insert := func(writer *gorm.DB) {
			testutil.MustExec(t, writer, `
				INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, after_state, occurred_at)
				VALUES (?, 'admin_user', 'owner@example.test', ?, 'withdrawal', ?, jsonb_build_object('reason', ?::text),
				        clock_timestamp() - make_interval(secs => ?))`, id, action, target.String(), reason, age.Seconds())
		}
		// The console's role gets the database's clock whatever it sends, so an older row is the owner's.
		if age != 0 {
			insert(db)
		} else {
			testutil.WithPostgresRole(t, db, testutil.PostgresAdminRole, insert)
		}
		return id
	}
	viaConsole := func(event uuid.UUID) FailPayoutRequest {
		return FailPayoutRequest{
			WithdrawalID: payout, Reason: failPayoutReason, Operator: "operator:console", ConsoleAuditEventID: event,
		}
	}
	for name, tc := range map[string]struct {
		event uuid.UUID
		want  string
	}{
		"no such row":     {uuid.New(), "does not exist"},
		"another action":  {consoleRow("admin_console.withdrawals.fail_consumed_nonce", payout, failPayoutReason, 0), "is not a console operator's decision"},
		"another payout":  {consoleRow(failPayoutConsoleAction, uuid.New(), failPayoutReason, 0), "records another decision"},
		"another reason":  {consoleRow(failPayoutConsoleAction, payout, "a different reason", 0), "records another decision"},
		"an earlier time": {consoleRow(failPayoutConsoleAction, payout, failPayoutReason, 10*time.Minute), "not from the last few minutes"},
	} {
		_, err := failPayoutAsRuntime(t, db, viaConsole(tc.event))
		if !errors.Is(err, ErrInvalidFailPayout) || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: door = %v, want refused: %s", name, err, tc.want)
		}
	}
	if got := payoutAfterDoor(t, db, payout); got != "queued/-/-/false events=0 audits=0 case=operator_attention" {
		t.Fatalf("refused console calls left the payout %s", got)
	}

	event := consoleRow(failPayoutConsoleAction, payout, failPayoutReason, 0)
	failed, err := failPayoutAsRuntime(t, db, viaConsole(event))
	if err != nil || failed.FailedBy != "owner@example.test" || failed.ConsoleAuditEventID != event {
		t.Fatalf("the console's door = %+v, %v; want the person its audit row names", failed, err)
	}
	var metadata string
	if err := db.Raw(`SELECT actor_id || ' ' || (metadata ->> 'console_audit_event_id') || ' ' || (metadata ->> 'api_key')
		FROM audit_events WHERE id = ?`, failed.AuditEventID).Scan(&metadata).Error; err != nil ||
		metadata != "owner@example.test "+event.String()+" operator:console" {
		t.Fatalf("the door's audit row says %q (%v)", metadata, err)
	}
}

func TestThePayoutDoorValidatesItsRequest(t *testing.T) {
	db := testutilDB(t)
	network, asset := seedTronNetwork(t, db)
	payout := seedQueuedPayout(t, db, network, asset, 2*PayoutOverdueAfter)
	for name, tc := range map[string]struct {
		request FailPayoutRequest
		want    error
	}{
		"no payout":         {FailPayoutRequest{Operator: "alice", Reason: "r"}, ErrInvalidFailPayout},
		"no operator":       {FailPayoutRequest{WithdrawalID: payout, Operator: " ", Reason: "r"}, ErrInvalidFailPayout},
		"no reason":         {FailPayoutRequest{WithdrawalID: payout, Operator: "alice", Reason: "  "}, ErrInvalidFailPayout},
		"a long reason":     {FailPayoutRequest{WithdrawalID: payout, Operator: "alice", Reason: strings.Repeat("я", 201)}, ErrInvalidFailPayout},
		"a two-line reason": {FailPayoutRequest{WithdrawalID: payout, Operator: "alice", Reason: "one\ntwo"}, ErrInvalidFailPayout},
		"an unknown payout": {FailPayoutRequest{WithdrawalID: uuid.New(), Operator: "alice", Reason: "r"}, ErrFailPayoutNotFound},
	} {
		if _, err := failPayoutAsRuntime(t, db, tc.request); !errors.Is(err, tc.want) {
			t.Fatalf("%s: door = %v, want %v", name, err, tc.want)
		}
	}
	if got := payoutAfterDoor(t, db, payout); got != "queued/-/-/false events=0 audits=0 case=none" {
		t.Fatalf("refused requests left the payout %s", got)
	}
}

func TestTheFailPayoutCommandFailsThePayoutAndSaysSo(t *testing.T) {
	db := testutilDB(t)
	network, asset := seedTronNetwork(t, db)
	payout := seedQueuedPayout(t, db, network, asset, 2*PayoutOverdueAfter)
	var out strings.Builder
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := Run(context.Background(), runtime, Dependencies{}, &out, []string{"fail-payout", "-withdrawal", payout.String(),
			"-operator", "alice@example.com", "-reason", failPayoutReason}); err != nil {
			t.Fatalf("fail-payout: %v", err)
		}
	})
	if want := fmt.Sprintf("failed payout %s (chain %s) as failed_by_operator", payout, network); !strings.Contains(
		out.String(), want) {
		t.Fatalf("the command printed\n%s\nwant %q", out.String(), want)
	}
	if got := payoutAfterDoor(t, db, payout); got != "failed/failed_by_operator/false/true events=1 audits=1 case=none" {
		t.Fatalf("the payout is %s", got)
	}
}
