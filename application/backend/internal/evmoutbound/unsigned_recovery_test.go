package evmoutbound

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// Must outlast the fixture's own claim on a loaded host; expiry waits read the row.
const unsignedRecoveryTestLease = 3 * time.Second

// One constant on purpose: tests assert the claim is held, then wait it out, so a longer one only slows them.

type unsignedRecoveryFixture struct {
	storeFixture
	execution *Execution
}

func TestRecoverExpiredUnsignedClaimUsesDatabaseClockAndEmitsDeterministicEvent(t *testing.T) {
	t.Parallel()
	fixture := seedUnsignedRecoveryFixture(t, 10, unsignedRecoveryTestLease)

	if err := fixture.store.recoverExpiredUnsignedClaimAllNetworks(t.Context(), "unsigned-recovery-worker"); err != nil {
		t.Fatalf("live unsigned recovery: %v", err)
	}
	assertUnsignedRecoveryStatus(t, fixture, "signing", 0)

	waitForRecoveryLeaseExpiry(t, fixture.db, fixture.execution.Lease.WithdrawalID)
	before := databaseTime(t, fixture.db)
	if err := fixture.store.recoverExpiredUnsignedClaimAllNetworks(t.Context(), "unsigned-recovery-worker"); err != nil {
		t.Fatalf("expired unsigned recovery: %v", err)
	}
	after := databaseTime(t, fixture.db)

	var withdrawal struct {
		Status         string
		AttemptCount   int        `gorm:"column:attempt_count"`
		NextAttemptAt  *time.Time `gorm:"column:next_attempt_at"`
		LeaseOwner     *string    `gorm:"column:lease_owner"`
		LeaseAcquired  *time.Time `gorm:"column:lease_acquired_at"`
		LeaseExpiresAt *time.Time `gorm:"column:lease_expires_at"`
		LastError      *string    `gorm:"column:last_error"`
		LastErrorAt    *time.Time `gorm:"column:last_error_at"`
		UpdatedAt      time.Time  `gorm:"column:updated_at"`
	}
	if err := fixture.db.Raw(`
		SELECT status, attempt_count, next_attempt_at, lease_owner,
		       lease_acquired_at, lease_expires_at, last_error, last_error_at, updated_at
		  FROM withdrawals WHERE id = ?
	`, fixture.execution.Lease.WithdrawalID).Scan(&withdrawal).Error; err != nil {
		t.Fatalf("load requeued unsigned claim: %v", err)
	}
	if withdrawal.Status != "queued" || withdrawal.AttemptCount != 1 || withdrawal.NextAttemptAt == nil ||
		withdrawal.LeaseOwner != nil || withdrawal.LeaseAcquired != nil || withdrawal.LeaseExpiresAt != nil ||
		withdrawal.LastError == nil || *withdrawal.LastError != unsignedClaimExpiredCode ||
		withdrawal.LastErrorAt == nil {
		t.Fatalf("requeued unsigned claim = %+v", withdrawal)
	}
	for name, timestamp := range map[string]time.Time{
		"next attempt": *withdrawal.NextAttemptAt,
		"last error":   *withdrawal.LastErrorAt,
		"updated":      withdrawal.UpdatedAt,
	} {
		if timestamp.Before(before) || timestamp.After(after) {
			t.Fatalf("%s database time %s outside [%s, %s]", name, timestamp, before, after)
		}
	}

	event := loadUnsignedRecoveryEvent(t, fixture, "queued")
	if event.EventType != unsignedClaimRetryEvent || event.DeduplicationKey !=
		"withdrawal:"+fixture.execution.Lease.WithdrawalID.String()+":"+unsignedClaimRetryEvent+
			":unsigned_claim:1" || event.OccurredAt.Before(before) || event.OccurredAt.After(after) ||
		!event.OccurredAt.Equal(event.AvailableAt) || !event.OccurredAt.Equal(event.CreatedAt) {
		t.Fatalf("unsigned recovery outbox event = %+v", event)
	}
	var payload map[string]any
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		t.Fatalf("decode unsigned recovery payload: %v", err)
	}
	if payload["status"] != "queued" || payload["reason_code"] != unsignedClaimExpiredCode ||
		payload["withdrawal_id"] != fixture.execution.Lease.WithdrawalID.String() ||
		payload["network_id"] != fixture.blockchainID.String() ||
		strings.Contains(string(event.Payload), fixture.execution.Lease.Owner) {
		t.Fatalf("unsafe or incomplete unsigned recovery payload = %s", event.Payload)
	}

	if err := fixture.store.recoverExpiredUnsignedClaimAllNetworks(t.Context(), "unsigned-recovery-worker"); err != nil {
		t.Fatalf("replayed unsigned recovery: %v", err)
	}
	assertUnsignedRecoveryStatus(t, fixture, "queued", 1)
}

// The lifecycle trigger's data plus why and how many attempts: one payout event shape, written as the runtime role.
func TestTheRetryScheduledEventHasTheLifecycleShapeAsTheRuntimeRole(t *testing.T) {
	t.Parallel()
	fixture := seedUnsignedRecoveryFixture(t, 10, unsignedRecoveryTestLease)
	waitForRecoveryLeaseExpiry(t, fixture.db, fixture.execution.Lease.WithdrawalID)
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.recoverExpiredUnsignedClaimAllNetworks(t.Context(), "unsigned-recovery-worker"); err != nil {
			t.Fatalf("recover the expired claim as the runtime role: %v", err)
		}
	})

	var withdrawal struct {
		NetworkID string `gorm:"column:network_id"`
		AssetID   string `gorm:"column:asset_id"`
		RawAmount string `gorm:"column:raw_amount"`
	}
	if err := fixture.db.Raw(`
		SELECT blockchain_id::text AS network_id, chain_asset_id::text AS asset_id, raw_amount
		  FROM withdrawals WHERE id = ?
	`, fixture.execution.Lease.WithdrawalID).Scan(&withdrawal).Error; err != nil {
		t.Fatal(err)
	}
	event := loadUnsignedRecoveryEvent(t, fixture, "queued")
	var got map[string]any
	if err := json.Unmarshal(event.Payload, &got); err != nil {
		t.Fatalf("no decodable withdrawal.retry_scheduled event: %v (%q)", err, event.Payload)
	}
	want := map[string]any{
		"withdrawal_id": fixture.execution.Lease.WithdrawalID.String(),
		"network_id":    withdrawal.NetworkID,
		"status":        "queued",
		"amounts":       []any{map[string]any{"asset_id": withdrawal.AssetID, "amount": withdrawal.RawAmount}},
		"reason_code":   unsignedClaimExpiredCode,
		"attempt_count": float64(1),
		"max_attempts":  float64(10),
	}
	if withdrawal.RawAmount == "" || !reflect.DeepEqual(got, want) {
		t.Fatalf("withdrawal.retry_scheduled data = %v, want %v", got, want)
	}
}

func TestRecoverExpiredUnsignedClaimIsReplicaSafe(t *testing.T) {
	t.Parallel()
	fixture := seedUnsignedRecoveryFixture(t, 10, unsignedRecoveryTestLease)
	waitForRecoveryLeaseExpiry(t, fixture.db, fixture.execution.Lease.WithdrawalID)
	second, err := NewStore(fixture.db)
	if err != nil {
		t.Fatalf("create second unsigned recovery store: %v", err)
	}

	start := make(chan struct{})
	errs := make(chan error, 2)
	var workers sync.WaitGroup
	for _, store := range []*Store{fixture.store, second} {
		store := store
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			errs <- store.recoverExpiredUnsignedClaimAllNetworks(t.Context(), "replica-unsigned-recovery")
		}()
	}
	close(start)
	workers.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("replica unsigned recovery: %v", err)
		}
	}
	assertUnsignedRecoveryStatus(t, fixture, "queued", 1)
}

func TestRecoverExpiredUnsignedClaimFailsAtMaximumAttempts(t *testing.T) {
	t.Parallel()
	fixture := seedUnsignedRecoveryFixture(t, 1, unsignedRecoveryTestLease)
	waitForRecoveryLeaseExpiry(t, fixture.db, fixture.execution.Lease.WithdrawalID)
	before := databaseTime(t, fixture.db)
	if err := fixture.store.recoverExpiredUnsignedClaimAllNetworks(t.Context(), "exhausted-unsigned-recovery"); err != nil {
		t.Fatalf("recover exhausted unsigned claim: %v", err)
	}
	after := databaseTime(t, fixture.db)

	var withdrawal struct {
		Status           string
		FailureCode      *string    `gorm:"column:failure_code"`
		FailureMessage   *string    `gorm:"column:failure_message"`
		FailureRetryable *bool      `gorm:"column:failure_retryable"`
		CompletedAt      *time.Time `gorm:"column:completed_at"`
		LeaseOwner       *string    `gorm:"column:lease_owner"`
	}
	if err := fixture.db.Raw(`
		SELECT status, failure_code, failure_message, failure_retryable,
		       completed_at, lease_owner
		  FROM withdrawals WHERE id = ?
	`, fixture.execution.Lease.WithdrawalID).Scan(&withdrawal).Error; err != nil {
		t.Fatalf("load exhausted unsigned claim: %v", err)
	}
	if withdrawal.Status != "failed" || withdrawal.FailureCode == nil ||
		*withdrawal.FailureCode != unsignedClaimExhaustedCode || withdrawal.FailureMessage == nil ||
		*withdrawal.FailureMessage != "Withdrawal preparation attempts were exhausted." ||
		withdrawal.FailureRetryable == nil || *withdrawal.FailureRetryable ||
		withdrawal.CompletedAt == nil || withdrawal.CompletedAt.Before(before) ||
		withdrawal.CompletedAt.After(after) || withdrawal.LeaseOwner != nil {
		t.Fatalf("exhausted unsigned claim = %+v", withdrawal)
	}
	var terminal struct {
		EventType string `gorm:"column:event_type"`
		Payload   string `gorm:"column:payload"`
	}
	if err := fixture.db.Raw(`
		SELECT event_type, payload::text AS payload
		  FROM outbox_events
		 WHERE aggregate_type = 'withdrawal' AND aggregate_id = ?
		   AND event_type LIKE 'withdrawal.%'
		   AND event_type IN ('withdrawal.failed', 'withdrawal.attempts_exhausted')
	`, fixture.execution.Lease.WithdrawalID.String()).Scan(&terminal).Error; err != nil {
		t.Fatalf("load the exhausted terminal event: %v", err)
	}
	if terminal.EventType != "withdrawal.attempts_exhausted" {
		t.Fatalf("exhausted event type = %q", terminal.EventType)
	}
	if !strings.Contains(terminal.Payload, `"amounts"`) ||
		!strings.Contains(terminal.Payload, unsignedClaimExhaustedCode) {
		t.Fatalf("exhausted event payload = %s", terminal.Payload)
	}
	assertUnsignedRecoveryStatus(t, fixture, "failed", 0)
}

func TestRecoverExpiredUnsignedClaimRejectsPartialEvidenceWithoutLeaks(t *testing.T) {
	t.Parallel()
	fixture := seedUnsignedRecoveryFixture(t, 10, unsignedRecoveryTestLease)
	allocationID := addNonceAllocation(t, fixture.storeFixture, fixture.execution.Lease)
	waitForRecoveryLeaseExpiry(t, fixture.db, fixture.execution.Lease.WithdrawalID)

	const secret = "unsigned-recovery-provider-credential"
	invalidActor := strings.Repeat(secret, 10)
	err := fixture.store.recoverExpiredUnsignedClaimAllNetworks(t.Context(), invalidActor)
	if !errors.Is(err, ErrInvalidUnsignedClaimRecovery) || strings.Contains(err.Error(), secret) {
		t.Fatalf("invalid actor error = %v", err)
	}
	err = fixture.store.recoverExpiredUnsignedClaimAllNetworks(t.Context(), "partial-evidence-recovery")
	if !errors.Is(err, ErrExpiredUnsignedClaimEvidence) ||
		err.Error() != ErrExpiredUnsignedClaimEvidence.Error() ||
		strings.Contains(err.Error(), fixture.execution.Lease.WithdrawalID.String()) {
		t.Fatalf("partial evidence recovery error = %v", err)
	}

	assertUnsignedRecoveryStatus(t, fixture, "signing", 0)
	var status string
	if err := fixture.db.Raw("SELECT status FROM evm_nonce_allocations WHERE id = ?", allocationID).
		Scan(&status).Error; err != nil {
		t.Fatalf("load preserved nonce allocation: %v", err)
	}
	if status != "allocated" {
		t.Fatalf("partial nonce allocation status = %q", status)
	}
}

func TestRecoverExpiredUnsignedClaimNoWorkIsIdempotent(t *testing.T) {
	t.Parallel()
	fixture := seedStoreFixture(t, fixtureOptions{
		withdrawals: 1, runtimeActivate: -time.Minute, signerActivate: -time.Minute,
	})
	for range 2 {
		if err := fixture.store.recoverExpiredUnsignedClaimAllNetworks(t.Context(), "idle-unsigned-recovery"); err != nil {
			t.Fatalf("idle unsigned recovery: %v", err)
		}
	}
	assertQueuedUnclaimed(t, fixture.db, fixture.withdrawalIDs[0])
	// Excludes withdrawal.queued, which the trigger emits at creation.
	var count int64
	if err := fixture.db.Model(&models.OutboxEvent{}).
		Where("aggregate_id = ? AND event_type <> 'withdrawal.queued'",
			fixture.withdrawalIDs[0].String()).Count(&count).Error; err != nil {
		t.Fatalf("count idle unsigned recovery events: %v", err)
	}
	if count != 0 {
		t.Fatalf("idle unsigned recovery events = %d", count)
	}
}

func TestRecoverExpiredUnsignedClaimSkipsPreparedEvidenceAlreadyInReconciliation(t *testing.T) {
	t.Parallel()
	fixture := seedRecoveryPreparedFixture(t, recoveryTestLease)
	waitForRecoveryLeaseExpiry(t, fixture.db, fixture.prepared.WithdrawalID)
	if err := fixture.store.recoverExpiredPreparedAttemptAllNetworks(t.Context(), "prepared-recovery"); err != nil {
		t.Fatalf("recover prepared attempt: %v", err)
	}
	if err := fixture.store.recoverExpiredUnsignedClaimAllNetworks(t.Context(), "unsigned-recovery"); err != nil {
		t.Fatalf("unsigned recovery revisited reconciliation-owned evidence: %v", err)
	}
	assertRecoveryCaseCount(t, fixture.db, fixture.prepared.WithdrawalID, 1)
}

func TestRecoverExpiredUnsignedClaimOutboxConflictRollsBackTransition(t *testing.T) {
	t.Parallel()
	fixture := seedUnsignedRecoveryFixture(t, 10, unsignedRecoveryTestLease)
	waitForRecoveryLeaseExpiry(t, fixture.db, fixture.execution.Lease.WithdrawalID)
	now := databaseTime(t, fixture.db)
	withdrawalID := fixture.execution.Lease.WithdrawalID
	event := models.OutboxEvent{
		ID: expiredUnsignedClaimEventID(withdrawalID, fixture.execution.Lease.FencingToken, "queued"),
		DeduplicationKey: "withdrawal:" + withdrawalID.String() + ":" + unsignedClaimRetryEvent +
			":unsigned_claim:1",
		EventType: "conflicting.event", AggregateType: "withdrawal", AggregateID: withdrawalID.String(),
		SchemaVersion: 1, Payload: datatypes.JSON([]byte(`{"fixture":true}`)),
		OccurredAt: now, AvailableAt: now, CreatedAt: now,
	}
	createModel(t, fixture.db, &event)

	err := fixture.store.recoverExpiredUnsignedClaimAllNetworks(t.Context(), "outbox-conflict-recovery")
	if !errors.Is(err, ErrUnsignedClaimRecoveryFailed) ||
		!strings.HasPrefix(err.Error(), ErrUnsignedClaimRecoveryFailed.Error()+": ") {
		t.Fatalf("outbox conflict recovery error = %v", err)
	}
	assertUnsignedRecoveryStatus(t, fixture, "signing", 0)
	var lastError *string
	if err := fixture.db.Raw("SELECT last_error FROM withdrawals WHERE id = ?", withdrawalID).
		Scan(&lastError).Error; err != nil {
		t.Fatalf("load rolled-back unsigned claim: %v", err)
	}
	if lastError != nil {
		t.Fatalf("outbox conflict leaked withdrawal transition: last_error=%q", *lastError)
	}
}

func seedUnsignedRecoveryFixture(t *testing.T, maxAttempts int, leaseDuration time.Duration) unsignedRecoveryFixture {
	t.Helper()
	fixture := seedStoreFixture(t, fixtureOptions{
		withdrawals: 1, runtimeActivate: -time.Minute, signerActivate: -time.Minute,
	})
	withdrawalID := fixture.withdrawalIDs[0]
	if err := fixture.db.Exec("UPDATE withdrawals SET max_attempts = ? WHERE id = ?", maxAttempts, withdrawalID).Error; err != nil {
		t.Fatalf("set unsigned recovery maximum attempts: %v", err)
	}
	execution, err := fixture.store.claimAllNetworks(t.Context(), "stalled-signing-worker", leaseDuration)
	if err != nil {
		t.Fatalf("claim unsigned recovery fixture: %v", err)
	}
	return unsignedRecoveryFixture{storeFixture: fixture, execution: execution}
}

func loadUnsignedRecoveryEvent(t *testing.T, fixture unsignedRecoveryFixture, status string) models.OutboxEvent {
	t.Helper()
	id := expiredUnsignedClaimEventID(
		fixture.execution.Lease.WithdrawalID,
		fixture.execution.Lease.FencingToken,
		status,
	)
	var event models.OutboxEvent
	if err := fixture.db.First(&event, "id = ?", id).Error; err != nil {
		t.Fatalf("load unsigned recovery event: %v", err)
	}
	return event
}

func assertUnsignedRecoveryStatus(t *testing.T, fixture unsignedRecoveryFixture, status string, eventCount int64) {
	t.Helper()
	var persistedStatus string
	if err := fixture.db.Raw("SELECT status FROM withdrawals WHERE id = ?", fixture.execution.Lease.WithdrawalID).
		Scan(&persistedStatus).Error; err != nil {
		t.Fatalf("load unsigned recovery status: %v", err)
	}
	if persistedStatus != status {
		t.Fatalf("unsigned recovery status = %q, want %q", persistedStatus, status)
	}
	// Only the event this lane writes; the trigger's transitions are tested elsewhere.
	var count int64
	if err := fixture.db.Model(&models.OutboxEvent{}).
		Where("aggregate_type = 'withdrawal' AND aggregate_id = ? AND event_type = ?",
			fixture.execution.Lease.WithdrawalID.String(), unsignedClaimRetryEvent).
		Count(&count).Error; err != nil {
		t.Fatalf("count unsigned recovery events: %v", err)
	}
	if count != eventCount {
		t.Fatalf("unsigned recovery event count = %d, want %d", count, eventCount)
	}
}
