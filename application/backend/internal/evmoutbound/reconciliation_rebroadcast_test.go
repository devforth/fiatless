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
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			prepared, err := fixture.store.PrepareReconciliationRebroadcast(t.Context(), lease)
			results <- prepareResult{prepared: prepared, err: err}
		}()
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
	before := loadReconciliationRebroadcastSnapshot(t, fixture, prepared)
	if before.AttemptStatus != "started" || before.CaseStatus != "running" ||
		before.NonceStatus != "reconciliation_required" || before.WithdrawalStatus != "signing" ||
		before.OutboxEvents != 0 || before.ActiveHolds != 2 {
		t.Fatalf("hash conflict mutated rebroadcast state: %+v", before)
	}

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

	after := loadReconciliationRebroadcastSnapshot(t, fixture, prepared)
	if after.AttemptStatus != "accepted" || !after.AcceptedContext ||
		after.ProviderReference == nil || *after.ProviderReference != prepared.TxHash ||
		after.AttemptCompletedAt == nil || after.CaseStatus != "resolved" ||
		after.CaseOwner != nil || after.ResolutionCode == nil ||
		*after.ResolutionCode != reconciliationRebroadcastResolutionCode ||
		after.ResolutionActor == nil || *after.ResolutionActor != prepared.Owner ||
		after.ResolvedAt == nil || !after.ResolvedAt.Equal(*after.AttemptCompletedAt) ||
		after.NonceStatus != "broadcast" || after.NonceBroadcastAt == nil ||
		after.WithdrawalStatus != "broadcast" || after.WithdrawalTxHash == nil ||
		*after.WithdrawalTxHash != prepared.TxHash || after.WithdrawalBroadcastAt == nil ||
		!after.WithdrawalBroadcastAt.Equal(*after.AttemptCompletedAt) ||
		after.WithdrawalLeaseOwner != nil || after.WithdrawalLeaseStart != nil ||
		after.WithdrawalLeaseEnd != nil || after.ActiveHolds != 2 || after.OutboxEvents != 1 ||
		!bytes.Equal(after.IntentBytes, fixture.prepared.SignedTransactionBytes()) {
		t.Fatalf("accepted reconciliation rebroadcast state = %+v", after.redacted())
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

	state := loadReconciliationRebroadcastSnapshot(t, fixture, prepared)
	if state.AttemptStatus != "ambiguous" || !state.AmbiguousContext ||
		state.AttemptSafeCode == nil || *state.AttemptSafeCode != safeCode ||
		state.AttemptCompletedAt == nil || state.CaseStatus != "retry" || state.CaseOwner != nil ||
		state.NextAttemptAt == nil || state.CaseSafeCode == nil || *state.CaseSafeCode != safeCode ||
		state.CaseLastErrorAt == nil || !state.CaseLastErrorAt.Equal(*state.AttemptCompletedAt) ||
		state.NonceStatus != "reconciliation_required" || state.NonceBroadcastAt != nil ||
		state.WithdrawalStatus != "signing" || state.WithdrawalTxHash != nil ||
		state.WithdrawalBroadcastAt != nil || state.ActiveHolds != 2 || state.OutboxEvents != 0 ||
		!bytes.Equal(state.IntentBytes, fixture.prepared.SignedTransactionBytes()) {
		t.Fatalf("ambiguous reconciliation rebroadcast state = %+v", state.redacted())
	}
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

	state := loadReconciliationRebroadcastSnapshot(t, fixture, prepared)
	if state.CaseStatus != "operator_attention" || state.CaseOwner != nil ||
		state.NextAttemptAt != nil || state.AttentionReason == nil ||
		*state.AttentionReason != reconciliationExhaustedCode || state.AttentionRequestedAt == nil ||
		state.AttemptCompletedAt == nil || !state.AttentionRequestedAt.Equal(*state.AttemptCompletedAt) ||
		state.CaseSafeCode == nil || *state.CaseSafeCode != safeCode ||
		state.NonceStatus != "reconciliation_required" || state.WithdrawalStatus != "signing" ||
		state.ActiveHolds != 2 || state.OutboxEvents != 0 ||
		!bytes.Equal(state.IntentBytes, fixture.prepared.SignedTransactionBytes()) {
		t.Fatalf("max-attempt reconciliation rebroadcast state = %+v", state.redacted())
	}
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
		assertNoReconciliationRebroadcastAttempt(t, fixture)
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
		assertNoReconciliationRebroadcastAttempt(t, fixture)
	})
}

func TestReconciliationRebroadcastAcceptedVersusAmbiguousIsSingleOutcome(t *testing.T) {
	t.Parallel()
	fixture, _, prepared := claimAndPrepareReconciliationRebroadcast(t, "race-rebroadcast-worker")
	start := make(chan struct{})
	errs := make(chan error, 2)
	var workers sync.WaitGroup
	workers.Add(2)
	go func() {
		defer workers.Done()
		<-start
		errs <- fixture.store.AcceptReconciliationRebroadcast(
			t.Context(), prepared, prepared.TxHash,
		)
	}()
	go func() {
		defer workers.Done()
		<-start
		errs <- fixture.store.MarkReconciliationRebroadcastAmbiguous(
			t.Context(), prepared, time.Minute, "concurrent_outcome_unknown",
		)
	}()
	close(start)
	workers.Wait()
	close(errs)

	succeeded, conflicted := 0, 0
	for err := range errs {
		switch {
		case err == nil:
			succeeded++
		case errors.Is(err, ErrReconciliationRebroadcastConflict):
			conflicted++
		default:
			t.Fatalf("concurrent reconciliation transition error = %v", err)
		}
	}
	if succeeded != 1 || conflicted != 1 {
		t.Fatalf("concurrent reconciliation success/conflict = %d/%d, want 1/1", succeeded, conflicted)
	}

	state := loadReconciliationRebroadcastSnapshot(t, fixture, prepared)
	switch state.AttemptStatus {
	case "accepted":
		if state.CaseStatus != "resolved" || state.NonceStatus != "broadcast" ||
			state.WithdrawalStatus != "broadcast" || state.ActiveHolds != 2 || state.OutboxEvents != 1 {
			t.Fatalf("incoherent accepted reconciliation outcome = %+v", state.redacted())
		}
	case "ambiguous":
		if state.CaseStatus != "retry" || state.NonceStatus != "reconciliation_required" ||
			state.WithdrawalStatus != "signing" || state.ActiveHolds != 2 || state.OutboxEvents != 0 {
			t.Fatalf("incoherent ambiguous reconciliation outcome = %+v", state.redacted())
		}
	default:
		t.Fatalf("concurrent reconciliation attempt status = %q", state.AttemptStatus)
	}
}

type reconciliationRebroadcastSnapshot struct {
	AttemptStatus      string     `gorm:"column:attempt_status"`
	ProviderReference  *string    `gorm:"column:provider_reference"`
	AttemptSafeCode    *string    `gorm:"column:attempt_safe_error_code"`
	AcceptedContext    bool       `gorm:"column:accepted_context"`
	AmbiguousContext   bool       `gorm:"column:ambiguous_context"`
	AttemptCompletedAt *time.Time `gorm:"column:attempt_completed_at"`

	CaseStatus           string     `gorm:"column:case_status"`
	CaseOwner            *string    `gorm:"column:case_owner"`
	NextAttemptAt        *time.Time `gorm:"column:next_attempt_at"`
	CaseSafeCode         *string    `gorm:"column:case_safe_error_code"`
	CaseLastErrorAt      *time.Time `gorm:"column:case_last_error_at"`
	AttentionReason      *string    `gorm:"column:attention_reason_code"`
	AttentionRequestedAt *time.Time `gorm:"column:attention_requested_at"`
	ResolutionCode       *string    `gorm:"column:resolution_code"`
	ResolutionActor      *string    `gorm:"column:resolution_actor_id"`
	ResolvedAt           *time.Time `gorm:"column:resolved_at"`

	NonceStatus           string     `gorm:"column:nonce_status"`
	NonceBroadcastAt      *time.Time `gorm:"column:nonce_broadcast_at"`
	WithdrawalStatus      string     `gorm:"column:withdrawal_status"`
	WithdrawalTxHash      *string    `gorm:"column:withdrawal_tx_hash"`
	WithdrawalBroadcastAt *time.Time `gorm:"column:withdrawal_broadcast_at"`
	WithdrawalLeaseOwner  *string    `gorm:"column:withdrawal_lease_owner"`
	WithdrawalLeaseStart  *time.Time `gorm:"column:withdrawal_lease_acquired_at"`
	WithdrawalLeaseEnd    *time.Time `gorm:"column:withdrawal_lease_expires_at"`
	ActiveHolds           int64      `gorm:"column:active_holds"`
	OutboxEvents          int64      `gorm:"column:outbox_events"`
	IntentBytes           []byte     `gorm:"column:signed_transaction_bytes"`
}

func (snapshot reconciliationRebroadcastSnapshot) redacted() reconciliationRebroadcastSnapshot {
	snapshot.IntentBytes = []byte("[REDACTED]")
	return snapshot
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

func TestReconciliationCanonicalSendDeferralIsExactIdempotentAndBudgetNeutral(t *testing.T) {
	t.Parallel()
	fixture, _, prepared := claimAndPrepareReconciliationRebroadcast(t, "deferred-rebroadcast-worker")
	for attempt := 1; attempt <= 2; attempt++ {
		if err := fixture.store.DeferReconciliationRebroadcast(
			t.Context(), prepared, time.Second, canonicalSendDeferredCode, defaultParkRefusedSendAfter,
		); err != nil {
			t.Fatalf("defer reconciliation send replay %d: %v", attempt, err)
		}
	}
	var state struct {
		Status       string
		AttemptCount int     `gorm:"column:attempt_count"`
		SafeCode     *string `gorm:"column:last_safe_error_code"`
	}
	if err := fixture.db.Raw(`
		SELECT status, attempt_count, last_safe_error_code
		  FROM outbound_reconciliation_cases WHERE id = ?
	`, fixture.caseID).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	if state.Status != "retry" || state.AttemptCount != 0 || state.SafeCode == nil ||
		*state.SafeCode != canonicalSendDeferredCode {
		t.Fatalf("budget-neutral deferred reconciliation = %#v", state)
	}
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

func loadReconciliationRebroadcastSnapshot(
	t *testing.T,
	fixture reconciliationFixture,
	prepared PreparedReconciliationRebroadcast,
) reconciliationRebroadcastSnapshot {
	t.Helper()
	var snapshot reconciliationRebroadcastSnapshot
	if err := fixture.db.Raw(`
		SELECT attempt.status AS attempt_status,
		       attempt.provider_reference,
		       attempt.safe_error_code AS attempt_safe_error_code,
		       attempt.safe_context = ?::jsonb AS accepted_context,
		       attempt.safe_context = ?::jsonb AS ambiguous_context,
		       attempt.completed_at AS attempt_completed_at,
		       reconciliation.status AS case_status,
		       reconciliation.lease_owner AS case_owner,
		       reconciliation.next_attempt_at,
		       reconciliation.last_safe_error_code AS case_safe_error_code,
		       reconciliation.last_error_at AS case_last_error_at,
		       reconciliation.attention_reason_code,
		       reconciliation.attention_requested_at,
		       reconciliation.resolution_code,
		       reconciliation.resolution_actor_id,
		       reconciliation.resolved_at,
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
		       intent.signed_transaction_bytes
		  FROM outbound_broadcast_attempts AS attempt
		  JOIN outbound_reconciliation_cases AS reconciliation
		    ON reconciliation.id = attempt.reconciliation_case_id
		  JOIN signed_transaction_intents AS intent
		    ON intent.id = attempt.signed_transaction_intent_id
		  JOIN evm_nonce_allocations AS allocation
		    ON allocation.id = intent.evm_nonce_allocation_id
		  JOIN withdrawals AS withdrawal
		    ON withdrawal.id = intent.withdrawal_id
		 WHERE attempt.id = ?
		   AND attempt.attempt_token = ?
	`, reconciliationRebroadcastAcceptedContext, reconciliationRebroadcastAmbiguousContext,
		withdrawalBroadcastEventKey(prepared.WithdrawalID), prepared.BroadcastAttemptID,
		prepared.BroadcastAttemptToken).Scan(&snapshot).Error; err != nil {
		t.Fatalf("load reconciliation rebroadcast snapshot: %v", err)
	}
	return snapshot
}

func assertNoReconciliationRebroadcastAttempt(t *testing.T, fixture reconciliationFixture) {
	t.Helper()
	var count int64
	if err := fixture.db.Raw(`
		SELECT count(*) FROM outbound_broadcast_attempts
		 WHERE reconciliation_case_id = ?
	`, fixture.caseID).Scan(&count).Error; err != nil {
		t.Fatalf("count reconciliation rebroadcast attempts: %v", err)
	}
	if count != 0 {
		t.Fatalf("reconciliation attempts after rejected fence = %d, want 0", count)
	}
}
