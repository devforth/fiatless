package evmoutbound

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestResolveObservedReconciliationUsesExactEvidenceAndReplays(t *testing.T) {
	t.Parallel()
	fixture, lease := claimObservedReconciliationFixture(t, "observed-resolution-worker", time.Minute)
	before := loadObservedReconciliationSnapshot(t, fixture)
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

	after := loadObservedReconciliationSnapshot(t, fixture)
	if after.CaseStatus != "resolved" || after.CaseOwner != nil ||
		after.ResolutionCode == nil || *after.ResolutionCode != observedReconciliationResolutionCode ||
		after.ResolutionActor == nil || *after.ResolutionActor != lease.Owner || after.ResolvedAt == nil ||
		after.NonceStatus != "broadcast" || after.NonceBroadcastAt == nil ||
		after.WithdrawalStatus != "broadcast" || after.WithdrawalTxHash == nil ||
		*after.WithdrawalTxHash != fixture.prepared.TxHash || after.WithdrawalBroadcastAt == nil ||
		!after.WithdrawalBroadcastAt.Equal(*after.ResolvedAt) || after.WithdrawalLeaseOwner != nil ||
		after.WithdrawalLeaseStart != nil || after.WithdrawalLeaseEnd != nil ||
		after.ActiveHolds != 2 || after.OutboxEvents != 1 || after.ReconciliationAttempts != 0 ||
		after.EventLifecycleShape == nil || !*after.EventLifecycleShape ||
		after.EventTxHash == nil || *after.EventTxHash != fixture.prepared.TxHash ||
		!bytes.Equal(after.IntentBytes, originalWire) {
		t.Fatalf("resolved observed reconciliation state = %+v", after.redacted())
	}
	if before.OriginalAttemptStatus != after.OriginalAttemptStatus ||
		before.OriginalAttemptSafeCode == nil || after.OriginalAttemptSafeCode == nil ||
		*before.OriginalAttemptSafeCode != *after.OriginalAttemptSafeCode ||
		before.OriginalAttemptCompletedAt == nil || after.OriginalAttemptCompletedAt == nil ||
		!before.OriginalAttemptCompletedAt.Equal(*after.OriginalAttemptCompletedAt) ||
		!after.OriginalAttemptAmbiguous {
		t.Fatalf("original ambiguous attempt changed: before=%+v after=%+v", before.redacted(), after.redacted())
	}
	if strings.Contains(after.EventPayload, "signed_transaction_bytes") ||
		strings.Contains(after.EventPayload, string(originalWire)) ||
		strings.Contains(after.EventPayload, unsafeOwner) {
		t.Fatalf("observed-resolution event exposed sensitive data: %s", after.EventPayload)
	}
}

func TestResolveObservedReconciliationConcurrentReplicasCreateOneOutcome(t *testing.T) {
	t.Parallel()
	fixture, lease := claimObservedReconciliationFixture(t, "observed-replica-worker", time.Minute)
	start := make(chan struct{})
	errs := make(chan error, 2)
	var workers sync.WaitGroup
	for range 2 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			errs <- fixture.store.ResolveObservedReconciliation(t.Context(), lease)
		}()
	}
	close(start)
	workers.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent observed-resolution replica: %v", err)
		}
	}

	state := loadObservedReconciliationSnapshot(t, fixture)
	if state.CaseStatus != "resolved" || state.NonceStatus != "broadcast" ||
		state.WithdrawalStatus != "broadcast" || state.ActiveHolds != 2 ||
		state.OutboxEvents != 1 || state.ReconciliationAttempts != 0 {
		t.Fatalf("concurrent observed-resolution outcome = %+v", state.redacted())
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
	unchanged := loadObservedReconciliationSnapshot(t, fixture)
	if unchanged.CaseStatus != "running" || unchanged.CaseOwner == nil ||
		*unchanged.CaseOwner != replacement.Owner || unchanged.CaseFence != replacement.FencingToken ||
		unchanged.NonceStatus != "reconciliation_required" || unchanged.WithdrawalStatus != "signing" ||
		unchanged.OutboxEvents != 0 || unchanged.ReconciliationAttempts != 0 || unchanged.ActiveHolds != 2 {
		t.Fatalf("stale observed resolver mutated state = %+v", unchanged.redacted())
	}
	if err := fixture.store.ResolveObservedReconciliation(t.Context(), replacement); err != nil {
		t.Fatalf("replacement observed resolver: %v", err)
	}
}

func TestResolveObservedReconciliationEvidenceConflictsRollBack(t *testing.T) {
	t.Parallel()
	t.Run("inactive hold", func(t *testing.T) {
		fixture, lease := claimObservedReconciliationFixture(t, "hold-conflict-observed-worker", time.Minute)
		now := databaseTime(t, fixture.db)
		result := fixture.db.Exec(`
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
		if err := fixture.store.ResolveObservedReconciliation(
			t.Context(), lease,
		); !errors.Is(err, ErrObservedReconciliationConflict) {
			t.Fatalf("inactive-hold observed resolution error = %v, want conflict", err)
		}
		state := loadObservedReconciliationSnapshot(t, fixture)
		assertObservedReconciliationDidNotTransition(t, state, 1, 0)
	})

	t.Run("outbox conflict", func(t *testing.T) {
		fixture, lease := claimObservedReconciliationFixture(t, "outbox-conflict-observed-worker", time.Minute)
		now := databaseTime(t, fixture.db)
		result := fixture.db.Exec(`
			INSERT INTO outbox_events (
				id, deduplication_key, event_type, aggregate_type,
				aggregate_id, schema_version, payload, occurred_at, available_at, created_at
			) VALUES (?, ?, 'withdrawal.broadcast', 'withdrawal', ?, 1,
			          '{"fixture":true,"conflicting":true}'::jsonb, ?, ?, ?)
		`, uuid.New(), withdrawalBroadcastEventKey(lease.WithdrawalID),
			lease.WithdrawalID.String(), now, now, now)
		if result.Error != nil || result.RowsAffected != 1 {
			t.Fatalf("seed conflicting observed outbox rows=%d err=%v", result.RowsAffected, result.Error)
		}
		if err := fixture.store.ResolveObservedReconciliation(
			t.Context(), lease,
		); !errors.Is(err, ErrObservedReconciliationConflict) {
			t.Fatalf("outbox-conflict observed resolution error = %v, want conflict", err)
		}
		state := loadObservedReconciliationSnapshot(t, fixture)
		assertObservedReconciliationDidNotTransition(t, state, 2, 1)
	})
}

type observedReconciliationSnapshot struct {
	CaseStatus      string     `gorm:"column:case_status"`
	CaseOwner       *string    `gorm:"column:case_owner"`
	CaseFence       int64      `gorm:"column:case_fence"`
	ResolutionCode  *string    `gorm:"column:resolution_code"`
	ResolutionActor *string    `gorm:"column:resolution_actor_id"`
	ResolvedAt      *time.Time `gorm:"column:resolved_at"`

	OriginalAttemptStatus      string     `gorm:"column:original_attempt_status"`
	OriginalAttemptSafeCode    *string    `gorm:"column:original_attempt_safe_error_code"`
	OriginalAttemptAmbiguous   bool       `gorm:"column:original_attempt_ambiguous"`
	OriginalAttemptCompletedAt *time.Time `gorm:"column:original_attempt_completed_at"`

	NonceStatus           string     `gorm:"column:nonce_status"`
	NonceBroadcastAt      *time.Time `gorm:"column:nonce_broadcast_at"`
	WithdrawalStatus      string     `gorm:"column:withdrawal_status"`
	WithdrawalTxHash      *string    `gorm:"column:withdrawal_tx_hash"`
	WithdrawalBroadcastAt *time.Time `gorm:"column:withdrawal_broadcast_at"`
	WithdrawalLeaseOwner  *string    `gorm:"column:withdrawal_lease_owner"`
	WithdrawalLeaseStart  *time.Time `gorm:"column:withdrawal_lease_acquired_at"`
	WithdrawalLeaseEnd    *time.Time `gorm:"column:withdrawal_lease_expires_at"`

	ActiveHolds            int64   `gorm:"column:active_holds"`
	OutboxEvents           int64   `gorm:"column:outbox_events"`
	ReconciliationAttempts int64   `gorm:"column:reconciliation_attempts"`
	EventLifecycleShape    *bool   `gorm:"column:event_lifecycle_shape"`
	EventTxHash            *string `gorm:"column:event_tx_hash"`
	EventPayload           string  `gorm:"column:event_payload"`
	IntentBytes            []byte  `gorm:"column:signed_transaction_bytes"`
}

func (snapshot observedReconciliationSnapshot) redacted() observedReconciliationSnapshot {
	snapshot.IntentBytes = []byte("[REDACTED]")
	return snapshot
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

func loadObservedReconciliationSnapshot(
	t *testing.T,
	fixture reconciliationFixture,
) observedReconciliationSnapshot {
	t.Helper()
	var snapshot observedReconciliationSnapshot
	if err := fixture.db.Raw(`
		SELECT reconciliation.status AS case_status,
		       reconciliation.lease_owner AS case_owner,
		       reconciliation.lease_fencing_token AS case_fence,
		       reconciliation.resolution_code,
		       reconciliation.resolution_actor_id,
		       reconciliation.resolved_at,
		       original_attempt.status AS original_attempt_status,
		       original_attempt.safe_error_code AS original_attempt_safe_error_code,
		       original_attempt.safe_context = ?::jsonb AS original_attempt_ambiguous,
		       original_attempt.completed_at AS original_attempt_completed_at,
		       allocation.status AS nonce_status,
		       allocation.broadcast_at AS nonce_broadcast_at,
		       withdrawal.status AS withdrawal_status,
		       withdrawal.tx_hash AS withdrawal_tx_hash,
		       withdrawal.broadcast_at AS withdrawal_broadcast_at,
		       withdrawal.lease_owner AS withdrawal_lease_owner,
		       withdrawal.lease_acquired_at AS withdrawal_lease_acquired_at,
		       withdrawal.lease_expires_at AS withdrawal_lease_expires_at,
		       (SELECT count(*) FROM withdrawal_reservations AS reservation
		         WHERE reservation.withdrawal_id = withdrawal.id
		           AND reservation.withdrawal_fencing_token = intent.withdrawal_fencing_token
		           AND reservation.status = 'active'
		           AND reservation.purpose IN ('principal', 'network_fee')) AS active_holds,
		       (SELECT count(*) FROM outbox_events AS event
		         WHERE event.deduplication_key = ?) AS outbox_events,
		       (SELECT count(*) FROM outbound_broadcast_attempts AS attempt
		         WHERE attempt.reconciliation_case_id = reconciliation.id) AS reconciliation_attempts,
		       (SELECT event.payload = public.withdrawal_event_payload(withdrawal) FROM outbox_events AS event
		         WHERE event.deduplication_key = ? LIMIT 1) AS event_lifecycle_shape,
		       (SELECT event.payload ->> 'tx_hash' FROM outbox_events AS event
		         WHERE event.deduplication_key = ? LIMIT 1) AS event_tx_hash,
		       COALESCE((SELECT event.payload::text FROM outbox_events AS event
		         WHERE event.deduplication_key = ? LIMIT 1), '') AS event_payload,
		       intent.signed_transaction_bytes
		  FROM outbound_reconciliation_cases AS reconciliation
		  JOIN signed_transaction_intents AS intent
		    ON intent.id = reconciliation.signed_transaction_intent_id
		  JOIN outbound_broadcast_attempts AS original_attempt
		    ON original_attempt.id = reconciliation.broadcast_attempt_id
		  JOIN evm_nonce_allocations AS allocation
		    ON allocation.id = intent.evm_nonce_allocation_id
		  JOIN withdrawals AS withdrawal
		    ON withdrawal.id = intent.withdrawal_id
		 WHERE reconciliation.id = ?
	`, broadcastAttemptAmbiguousSafeContext,
		withdrawalBroadcastEventKey(fixture.prepared.WithdrawalID),
		withdrawalBroadcastEventKey(fixture.prepared.WithdrawalID),
		withdrawalBroadcastEventKey(fixture.prepared.WithdrawalID),
		withdrawalBroadcastEventKey(fixture.prepared.WithdrawalID),
		fixture.caseID).Scan(&snapshot).Error; err != nil {
		t.Fatalf("load observed reconciliation snapshot: %v", err)
	}
	return snapshot
}

func assertObservedReconciliationDidNotTransition(
	t *testing.T,
	state observedReconciliationSnapshot,
	wantActiveHolds int64,
	wantOutbox int64,
) {
	t.Helper()
	if state.CaseStatus != "running" || state.CaseOwner == nil || state.ResolutionCode != nil ||
		state.ResolutionActor != nil || state.ResolvedAt != nil ||
		state.OriginalAttemptStatus != "ambiguous" || !state.OriginalAttemptAmbiguous ||
		state.NonceStatus != "reconciliation_required" || state.NonceBroadcastAt != nil ||
		state.WithdrawalStatus != "signing" || state.WithdrawalTxHash != nil ||
		state.WithdrawalBroadcastAt != nil || state.ActiveHolds != wantActiveHolds ||
		state.OutboxEvents != wantOutbox || state.ReconciliationAttempts != 0 {
		t.Fatalf("observed reconciliation conflict partially transitioned state = %+v", state.redacted())
	}
}
