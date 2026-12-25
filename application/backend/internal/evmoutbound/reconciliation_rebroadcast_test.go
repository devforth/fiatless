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

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

func TestPrepareReconciliationRebroadcastIsExactIdempotentAndReplicaSafe(t *testing.T) {
	t.Parallel()
	fixture := seedReconciliationFixture(t)
	lease, err := fixture.store.claimReconciliationAllNetworks(
		t.Context(), "exact-rebroadcast-worker", time.Minute,
	)
	if err != nil {
		t.Fatalf("claim reconciliation rebroadcast: %v", err)
	}

	start := make(chan struct{})
	type prepareResult struct {
		prepared PreparedReconciliationRebroadcast
		err      error
	}
	results := make(chan prepareResult, 2)
	var workers sync.WaitGroup
	for range 2 {
		workers.Go(func() {
			<-start
			prepared, err := fixture.store.PrepareReconciliationRebroadcast(t.Context(), lease)
			results <- prepareResult{prepared: prepared, err: err}
		})
	}
	close(start)
	workers.Wait()
	close(results)

	var first PreparedReconciliationRebroadcast
	senders := 0
	for result := range results {
		if result.err != nil {
			t.Fatalf("prepare reconciliation rebroadcast: %v", result.err)
		}
		if result.prepared.SendRequired {
			senders++
		}
		if first.BroadcastAttemptID == uuid.Nil {
			first = result.prepared
		} else if !samePreparedReconciliationRebroadcast(first, result.prepared) {
			t.Fatalf("replicas received different persisted attempts:\nfirst=%s\nsecond=%s", first, result.prepared)
		}
	}
	if senders != 1 {
		t.Fatalf("rebroadcast send authorizations = %d, want exactly 1", senders)
	}
	if first.CaseID != fixture.caseID ||
		first.BlockchainID != fixture.blockchainID || first.WithdrawalID != fixture.prepared.WithdrawalID ||
		first.SignedTransactionIntentID != fixture.prepared.SignedTransactionIntentID ||
		first.ReconciliationFencingToken != lease.FencingToken ||
		first.WithdrawalFencingToken != lease.WithdrawalFencingToken ||
		first.AttemptNumber != fixture.prepared.AttemptNumber+1 || first.Owner != lease.Owner ||
		first.ProviderID != fixture.prepared.ProviderID || first.TxHash != fixture.prepared.TxHash ||
		first.StartedAt.IsZero() {
		t.Fatalf("prepared reconciliation rebroadcast identity = %s", first)
	}

	originalWire := fixture.prepared.SignedTransactionBytes()
	if !bytes.Equal(first.SignedTransactionBytes(), originalWire) {
		t.Fatal("reconciliation rebroadcast did not return exact immutable bytes")
	}
	wire := first.SignedTransactionBytes()
	wire[0] ^= 0xff
	if bytes.Equal(wire, first.SignedTransactionBytes()) || bytes.Equal(wire, originalWire) {
		t.Fatal("reconciliation rebroadcast bytes alias caller-owned storage")
	}
	for _, formatted := range []string{fmt.Sprintf("%+v", first), fmt.Sprintf("%#v", first)} {
		if !strings.Contains(formatted, "[REDACTED]") || strings.Contains(formatted, string(originalWire)) {
			t.Fatalf("prepared reconciliation formatting exposed bytes: %s", formatted)
		}
	}

	var persisted struct {
		Count        int64     `gorm:"column:attempt_count"`
		AttemptID    uuid.UUID `gorm:"column:attempt_id"`
		AttemptToken uuid.UUID `gorm:"column:attempt_token"`
		Number       int       `gorm:"column:attempt_number"`
		Started      bool      `gorm:"column:started_exact"`
	}
	if err := fixture.db.Raw(`
		SELECT count(*) AS attempt_count,
		       min(id::text)::uuid AS attempt_id,
		       min(attempt_token::text)::uuid AS attempt_token,
		       min(attempt_number) AS attempt_number,
		       bool_and(status = 'started' AND
		                safe_context = ?::jsonb AND
		                provider_reference IS NULL AND safe_error_code IS NULL AND
		                completed_at IS NULL) AS started_exact
		  FROM outbound_broadcast_attempts
		 WHERE reconciliation_case_id = ?
		   AND reconciliation_fencing_token = ?
	`, reconciliationRebroadcastStartedContext, lease.CaseID, lease.FencingToken).
		Scan(&persisted).Error; err != nil {
		t.Fatalf("load persisted reconciliation rebroadcast: %v", err)
	}
	if persisted.Count != 1 || persisted.AttemptID != first.BroadcastAttemptID ||
		persisted.AttemptToken != first.BroadcastAttemptToken ||
		persisted.Number != first.AttemptNumber || !persisted.Started {
		t.Fatalf("persisted reconciliation rebroadcast = %+v", persisted)
	}
}

func TestAcceptReconciliationRebroadcastSettlesExactHashAndReplays(t *testing.T) {
	t.Parallel()
	fixture, _, prepared := claimAndPrepareReconciliationRebroadcast(t, "accept-rebroadcast-worker")
	wrongHash := "0x" + strings.Repeat("f", 64)
	if wrongHash == prepared.TxHash {
		wrongHash = "0x" + strings.Repeat("e", 64)
	}
	if err := fixture.store.AcceptReconciliationRebroadcast(
		t.Context(), prepared, wrongHash,
	); !errors.Is(err, ErrReconciliationRebroadcastConflict) {
		t.Fatalf("mismatched provider hash error = %v, want conflict", err)
	}
	requirePayoutRows(t, fixture.db, prepared.WithdrawalID, "after another hash", map[string]string{
		"last.id": prepared.BroadcastAttemptID.String(), "last.attempt_token": prepared.BroadcastAttemptToken.String(),
		"last.status": "started", "case.status": "running", "nonce.status": "reconciliation_required",
		"payout.status": "signing", "count.broadcast_events": "0", "count.fenced_holds": "2",
	})

	if err := fixture.store.AcceptReconciliationRebroadcast(
		t.Context(), prepared, prepared.TxHash,
	); err != nil {
		t.Fatalf("accept exact reconciliation rebroadcast: %v", err)
	}
	if err := fixture.store.AcceptReconciliationRebroadcast(
		t.Context(), prepared, prepared.TxHash,
	); err != nil {
		t.Fatalf("replay exact reconciliation acceptance: %v", err)
	}
	if err := fixture.store.MarkReconciliationRebroadcastAmbiguous(
		t.Context(), prepared, 0, "late_timeout",
	); !errors.Is(err, ErrReconciliationRebroadcastConflict) {
		t.Fatalf("ambiguous after accept error = %v, want conflict", err)
	}

	requirePayoutRows(t, fixture.db, prepared.WithdrawalID, "the accepted resend", map[string]string{
		"last.id": prepared.BroadcastAttemptID.String(), "last.attempt_token": prepared.BroadcastAttemptToken.String(),
		"last.status": "accepted", "last.safe_context": reconciliationRebroadcastAcceptedContext,
		"last.provider_reference": prepared.TxHash, "last.completed_at": "set",
		"last.reconciliation_case_id": "=case.id", "case.status": "resolved", "case.lease_owner": "-",
		"case.resolution_code":     reconciliationRebroadcastResolutionCode,
		"case.resolution_actor_id": prepared.Owner, "case.resolved_at": "=last.completed_at",
		"nonce.status": "broadcast", "nonce.broadcast_at": "set",
		"payout.status": "broadcast", "payout.tx_hash": prepared.TxHash, "payout.broadcast_at": "=last.completed_at",
		"payout.lease_owner": "-", "payout.lease_acquired_at": "-", "payout.lease_expires_at": "-",
		"count.fenced_holds": "2", "count.broadcast_events": "1",
		"intent.signed_transaction_bytes": storedBytes(fixture.prepared.SignedTransactionBytes()),
	})
}

// Two replicas record one resend: the ambiguous outcome waits for the accepted one and is refused as a conflict.
func TestAnAmbiguousRebroadcastWaitsForItsAcceptance(t *testing.T) {
	t.Parallel()
	fixture, _, prepared := claimAndPrepareReconciliationRebroadcast(t, "two-outcomes-worker")
	accepting := fixture.db.Begin()
	defer accepting.Rollback()
	store, err := NewStore(accepting)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AcceptReconciliationRebroadcast(t.Context(), prepared, prepared.TxHash); err != nil {
		t.Fatalf("accept the resend: %v", err)
	}
	ambiguous := make(chan error, 1)
	go func() {
		ambiguous <- fixture.store.MarkReconciliationRebroadcastAmbiguous(t.Context(), prepared, 0, "late_timeout")
	}()
	testutil.WaitForLockWait(t, fixture.db, "FOR UPDATE")
	if err := accepting.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := <-ambiguous; !errors.Is(err, ErrReconciliationRebroadcastConflict) {
		t.Fatalf("ambiguous beside the acceptance = %v, want conflict", err)
	}
}

func TestMarkReconciliationRebroadcastAmbiguousRetriesWithoutEvidenceLoss(t *testing.T) {
	t.Parallel()
	fixture, _, prepared := claimAndPrepareReconciliationRebroadcast(t, "ambiguous-rebroadcast-worker")
	unsafeCode := "https://user:password@rpc.invalid/private"
	if err := fixture.store.MarkReconciliationRebroadcastAmbiguous(
		t.Context(), prepared, time.Second, unsafeCode,
	); !errors.Is(err, ErrInvalidReconciliationRebroadcast) || strings.Contains(err.Error(), unsafeCode) {
		t.Fatalf("unsafe ambiguity code error = %v", err)
	}

	const safeCode = "rebroadcast_transport_unknown"
	if err := fixture.store.MarkReconciliationRebroadcastAmbiguous(
		t.Context(), prepared, 30*time.Second, safeCode,
	); err != nil {
		t.Fatalf("mark reconciliation rebroadcast ambiguous: %v", err)
	}
	if err := fixture.store.MarkReconciliationRebroadcastAmbiguous(
		t.Context(), prepared, 30*time.Second, safeCode,
	); err != nil {
		t.Fatalf("replay ambiguous reconciliation rebroadcast: %v", err)
	}
	if err := fixture.store.AcceptReconciliationRebroadcast(
		t.Context(), prepared, prepared.TxHash,
	); !errors.Is(err, ErrReconciliationRebroadcastConflict) {
		t.Fatalf("accept after ambiguous error = %v, want conflict", err)
	}

	requirePayoutRows(t, fixture.db, prepared.WithdrawalID, "the ambiguous resend", map[string]string{
		"last.id": prepared.BroadcastAttemptID.String(), "last.attempt_token": prepared.BroadcastAttemptToken.String(),
		"last.status": "ambiguous", "last.safe_context": reconciliationRebroadcastAmbiguousContext,
		"last.safe_error_code": safeCode, "last.completed_at": "set", "last.reconciliation_case_id": "=case.id",
		"case.status": "retry", "case.lease_owner": "-", "case.next_attempt_at": "set",
		"case.last_safe_error_code": safeCode, "case.last_error_at": "=last.completed_at",
		"nonce.status": "reconciliation_required", "nonce.broadcast_at": "-",
		"payout.status": "signing", "payout.tx_hash": "-", "payout.broadcast_at": "-",
		"count.fenced_holds": "2", "count.broadcast_events": "0",
		"intent.signed_transaction_bytes": storedBytes(fixture.prepared.SignedTransactionBytes()),
	})
}

func TestMarkReconciliationRebroadcastAmbiguousEscalatesAtMaxAttempts(t *testing.T) {
	t.Parallel()
	fixture := seedReconciliationFixture(t)
	var finalLease ReconciliationLease
	for {
		lease, err := fixture.store.claimReconciliationAllNetworks(
			t.Context(), "max-rebroadcast-worker", time.Minute,
		)
		if err != nil {
			t.Fatalf("claim reconciliation attempt: %v", err)
		}
		if lease.AttemptCount == lease.MaxAttempts {
			finalLease = lease
			break
		}
		if err := fixture.store.RetryReconciliation(
			t.Context(), lease, 0, "outcome_still_unknown",
		); err != nil {
			t.Fatalf("advance reconciliation attempt %d: %v", lease.AttemptCount, err)
		}
	}
	prepared, err := fixture.store.PrepareReconciliationRebroadcast(t.Context(), finalLease)
	if err != nil {
		t.Fatalf("prepare final reconciliation rebroadcast: %v", err)
	}
	const safeCode = "rebroadcast_budget_exhausted"
	if err := fixture.store.MarkReconciliationRebroadcastAmbiguous(
		t.Context(), prepared, 0, safeCode,
	); err != nil {
		t.Fatalf("escalate final ambiguous rebroadcast: %v", err)
	}
	if err := fixture.store.MarkReconciliationRebroadcastAmbiguous(
		t.Context(), prepared, 0, safeCode,
	); err != nil {
		t.Fatalf("replay final ambiguous rebroadcast: %v", err)
	}

	requirePayoutRows(t, fixture.db, prepared.WithdrawalID, "the resend that spent the budget", map[string]string{
		"last.id": prepared.BroadcastAttemptID.String(), "last.attempt_token": prepared.BroadcastAttemptToken.String(),
		"last.completed_at": "set", "last.reconciliation_case_id": "=case.id",
		"case.status": "operator_attention", "case.lease_owner": "-", "case.next_attempt_at": "-",
		"case.attention_reason_code":  reconciliationExhaustedCode,
		"case.attention_requested_at": "=last.completed_at", "case.last_safe_error_code": safeCode,
		"nonce.status": "reconciliation_required", "payout.status": "signing",
		"count.fenced_holds": "2", "count.broadcast_events": "0",
		"intent.signed_transaction_bytes": storedBytes(fixture.prepared.SignedTransactionBytes()),
	})
}

func TestReconciliationRebroadcastRejectsStaleAndExpiredDatabaseFences(t *testing.T) {
	t.Run("stale fence", func(t *testing.T) {
		fixture := seedReconciliationFixture(t)
		lease, err := fixture.store.claimReconciliationAllNetworks(t.Context(), "stale-rebroadcast-worker", time.Minute)
		if err != nil {
			t.Fatalf("claim stale-fence fixture: %v", err)
		}
		lease.FencingToken++
		if _, err := fixture.store.PrepareReconciliationRebroadcast(
			t.Context(), lease,
		); !errors.Is(err, ErrReconciliationLeaseLost) {
			t.Fatalf("stale-fence prepare error = %v, want lease lost", err)
		}
		requirePayoutRows(t, fixture.db, fixture.prepared.WithdrawalID, "after the refused fence",
			map[string]string{"count.attempts": "1"})
	})

	t.Run("expired database lease", func(t *testing.T) {
		fixture := seedReconciliationFixture(t)
		lease, err := fixture.store.claimReconciliationAllNetworks(
			t.Context(), "expired-rebroadcast-worker", 100*time.Millisecond,
		)
		if err != nil {
			t.Fatalf("claim expiring rebroadcast fixture: %v", err)
		}
		if err := fixture.db.Exec("SELECT pg_sleep(0.12)").Error; err != nil {
			t.Fatalf("expire reconciliation lease by database time: %v", err)
		}
		if _, err := fixture.store.PrepareReconciliationRebroadcast(
			t.Context(), lease,
		); !errors.Is(err, ErrReconciliationLeaseLost) {
			t.Fatalf("expired prepare error = %v, want lease lost", err)
		}
		requirePayoutRows(t, fixture.db, fixture.prepared.WithdrawalID, "after the refused fence",
			map[string]string{"count.attempts": "1"})
	})
}

func claimAndPrepareReconciliationRebroadcast(
	t *testing.T,
	owner string,
) (reconciliationFixture, ReconciliationLease, PreparedReconciliationRebroadcast) {
	t.Helper()
	fixture := seedReconciliationFixture(t)
	lease, err := fixture.store.claimReconciliationAllNetworks(t.Context(), owner, time.Minute)
	if err != nil {
		t.Fatalf("claim reconciliation rebroadcast fixture: %v", err)
	}
	prepared, err := fixture.store.PrepareReconciliationRebroadcast(t.Context(), lease)
	if err != nil {
		t.Fatalf("prepare reconciliation rebroadcast fixture: %v", err)
	}
	if !prepared.SendRequired {
		t.Fatal("first reconciliation preparation did not authorize its send")
	}
	return fixture, lease, prepared
}

func samePreparedReconciliationRebroadcast(
	left PreparedReconciliationRebroadcast,
	right PreparedReconciliationRebroadcast,
) bool {
	return left.CaseID == right.CaseID &&
		left.BlockchainID == right.BlockchainID && left.WithdrawalID == right.WithdrawalID &&
		left.SignedTransactionIntentID == right.SignedTransactionIntentID &&
		left.BroadcastAttemptID == right.BroadcastAttemptID &&
		left.BroadcastAttemptToken == right.BroadcastAttemptToken &&
		left.ReconciliationFencingToken == right.ReconciliationFencingToken &&
		left.WithdrawalFencingToken == right.WithdrawalFencingToken &&
		left.AttemptNumber == right.AttemptNumber && left.Owner == right.Owner &&
		left.ProviderID == right.ProviderID && left.TxHash == right.TxHash &&
		left.StartedAt.Equal(right.StartedAt) &&
		bytes.Equal(left.SignedTransactionBytes(), right.SignedTransactionBytes())
}
