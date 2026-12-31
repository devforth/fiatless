package evmoutbound

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

func TestResolveObservedReconciliationUsesExactEvidenceAndReplays(t *testing.T) {
	t.Parallel()
	fixture, lease := claimObservedReconciliationFixture(t, "observed-resolution-worker", time.Minute)
	before := requirePayoutRows(t, fixture.db, fixture.prepared.WithdrawalID, "before the resolution", map[string]string{
		"first.id": "=case.broadcast_attempt_id", "first.safe_error_code": "set", "first.completed_at": "set",
	})
	originalWire := fixture.prepared.SignedTransactionBytes()

	unsafeOwner := "https://user:password@rpc.invalid"
	unsafeLease := lease
	unsafeLease.Owner = unsafeOwner
	if err := fixture.store.ResolveObservedReconciliation(
		t.Context(), unsafeLease,
	); !errors.Is(err, ErrInvalidObservedReconciliation) || strings.Contains(err.Error(), unsafeOwner) {
		t.Fatalf("unsafe observed-resolution lease error = %v", err)
	}
	for _, formatted := range []string{fmt.Sprintf("%+v", lease), fmt.Sprintf("%#v", lease)} {
		if !strings.Contains(formatted, "[REDACTED]") || strings.Contains(formatted, string(originalWire)) {
			t.Fatalf("observed-resolution lease formatting exposed bytes: %s", formatted)
		}
	}

	if err := fixture.store.ResolveObservedReconciliation(t.Context(), lease); err != nil {
		t.Fatalf("resolve observed reconciliation: %v", err)
	}
	if err := fixture.store.ResolveObservedReconciliation(t.Context(), lease); err != nil {
		t.Fatalf("replay observed reconciliation after commit uncertainty: %v", err)
	}

	requirePayoutRows(t, fixture.db, fixture.prepared.WithdrawalID, "the resolved case", map[string]string{
		"case.id": fixture.caseID.String(), "case.status": "resolved", "case.lease_owner": "-",
		"case.resolution_code": observedReconciliationResolutionCode, "case.resolution_actor_id": lease.Owner,
		"case.resolved_at": "set", "nonce.status": "broadcast", "nonce.broadcast_at": "set",
		"payout.status": "broadcast", "payout.tx_hash": fixture.prepared.TxHash,
		"payout.broadcast_at": "=case.resolved_at", "payout.lease_owner": "-", "payout.lease_acquired_at": "-",
		"payout.lease_expires_at": "-", "count.fenced_holds": "2", "count.broadcast_events": "1",
		"intent.signed_transaction_bytes": storedBytes(originalWire),
		// The original ambiguous attempt stays the only one, as it was.
		"count.attempts": "1", "first.status": before["first.status"],
		"first.safe_error_code": before["first.safe_error_code"], "first.completed_at": before["first.completed_at"],
		"first.safe_context": broadcastAttemptAmbiguousSafeContext,
	})
	var event struct {
		Payload        string
		LifecycleShape bool    `gorm:"column:lifecycle_shape"`
		TxHash         *string `gorm:"column:tx_hash"`
	}
	if err := fixture.db.Raw(`
		SELECT event.payload::text AS payload, event.payload ->> 'tx_hash' AS tx_hash,
		       event.payload = public.withdrawal_event_payload(payout) AS lifecycle_shape
		  FROM outbox_events AS event JOIN withdrawals AS payout ON payout.id = ?
		 WHERE event.deduplication_key = ?`, fixture.prepared.WithdrawalID,
		withdrawalBroadcastEventKey(fixture.prepared.WithdrawalID)).Scan(&event).Error; err != nil {
		t.Fatal(err)
	}
	if !event.LifecycleShape || event.TxHash == nil || *event.TxHash != fixture.prepared.TxHash ||
		strings.Contains(event.Payload, "signed_transaction_bytes") ||
		strings.Contains(event.Payload, string(originalWire)) || strings.Contains(event.Payload, unsafeOwner) {
		t.Fatalf("the payout's broadcast event is %+v", event)
	}
}

// A second replica waits for the first one's outcome at the case and then reads it as done.
func TestResolveObservedReconciliationWaitsForAnotherReplicasOutcome(t *testing.T) {
	t.Parallel()
	fixture, lease := claimObservedReconciliationFixture(t, "observed-replica-worker", time.Minute)
	first := fixture.db.Begin()
	defer first.Rollback()
	store, err := NewStore(first)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ResolveObservedReconciliation(t.Context(), lease); err != nil {
		t.Fatalf("the first replica's resolution: %v", err)
	}
	second := make(chan error, 1)
	go func() { second <- fixture.store.ResolveObservedReconciliation(t.Context(), lease) }()
	testutil.WaitForLockWait(t, fixture.db, "FROM outbound_reconciliation_cases")
	if err := first.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := <-second; err != nil {
		t.Fatalf("the second replica's resolution = %v, want the finished one read back", err)
	}
}

func TestResolveObservedReconciliationRejectsExpiredStaleFence(t *testing.T) {
	fixture, stale := claimObservedReconciliationFixture(
		t, "expired-observed-worker", 100*time.Millisecond,
	)
	if err := fixture.db.Exec("SELECT pg_sleep(0.12)").Error; err != nil {
		t.Fatalf("expire observed reconciliation lease by database time: %v", err)
	}
	replacement, err := fixture.store.claimReconciliationAllNetworks(
		t.Context(), "replacement-observed-worker", time.Minute,
	)
	if err != nil {
		t.Fatalf("claim replacement observed reconciliation: %v", err)
	}
	if replacement.FencingToken != stale.FencingToken+1 {
		t.Fatalf("replacement observed fence = %d, want %d", replacement.FencingToken, stale.FencingToken+1)
	}
	if err := fixture.store.ResolveObservedReconciliation(
		t.Context(), stale,
	); !errors.Is(err, ErrReconciliationLeaseLost) {
		t.Fatalf("stale observed-resolution error = %v, want lease lost", err)
	}
	requirePayoutRows(t, fixture.db, fixture.prepared.WithdrawalID, "after the stale fence", map[string]string{
		"case.status": "running", "case.lease_owner": replacement.Owner,
		"case.lease_fencing_token": fmt.Sprint(replacement.FencingToken), "nonce.status": "reconciliation_required",
		"payout.status": "signing", "count.broadcast_events": "0", "count.attempts": "1", "count.fenced_holds": "2",
	})
	if err := fixture.store.ResolveObservedReconciliation(t.Context(), replacement); err != nil {
		t.Fatalf("replacement observed resolver: %v", err)
	}
}

func TestResolveObservedReconciliationEvidenceConflictsRollBack(t *testing.T) {
	t.Parallel()
	t.Run("inactive hold", func(t *testing.T) {
		fixture, lease := claimObservedReconciliationFixture(t, "hold-conflict-observed-worker", time.Minute)
		now := databaseTime(t, fixture.db)
		testutil.PastThePayoutEndingRules(t, fixture.db, func(tx *gorm.DB) {
			result := tx.Exec(`
				UPDATE withdrawal_reservations
				   SET status = 'released', release_reason_code = 'test_evidence_conflict',
				       released_by = 'test-fixture', terminal_at = ?, updated_at = ?
				 WHERE withdrawal_id = ?
				   AND withdrawal_fencing_token = ?
				   AND purpose = 'principal'
				   AND status = 'active'
			`, now, now, lease.WithdrawalID, lease.WithdrawalFencingToken)
			if result.Error != nil || result.RowsAffected != 1 {
				t.Fatalf("create inactive-hold conflict rows=%d err=%v", result.RowsAffected, result.Error)
			}
		})
		if err := fixture.store.ResolveObservedReconciliation(
			t.Context(), lease,
		); !errors.Is(err, ErrObservedReconciliationConflict) {
			t.Fatalf("inactive-hold observed resolution error = %v, want conflict", err)
		}
		requirePayoutRows(t, fixture.db, lease.WithdrawalID, "after the conflict", map[string]string{
			"case.status": "running", "case.lease_owner": "set", "case.resolution_code": "-",
			"case.resolution_actor_id": "-", "case.resolved_at": "-", "first.status": "ambiguous",
			"first.safe_context": broadcastAttemptAmbiguousSafeContext, "nonce.status": "reconciliation_required",
			"nonce.broadcast_at": "-", "payout.status": "signing", "payout.tx_hash": "-", "payout.broadcast_at": "-",
			"count.fenced_holds": "1", "count.broadcast_events": "0", "count.attempts": "1",
		})
	})
}

func claimObservedReconciliationFixture(
	t *testing.T,
	owner string,
	duration time.Duration,
) (reconciliationFixture, ReconciliationLease) {
	t.Helper()
	fixture := seedReconciliationFixture(t)
	lease, err := fixture.store.claimReconciliationAllNetworks(t.Context(), owner, duration)
	if err != nil {
		t.Fatalf("claim observed reconciliation fixture: %v", err)
	}
	return fixture, lease
}
