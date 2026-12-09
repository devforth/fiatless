package evmoutbound

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/withdrawalreaper"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Must outlast the fixture's own claim on a loaded host; expiry waits read the row.
const unsignedRecoveryTestLease = 3 * time.Second

// One constant on purpose: tests assert the claim is held, then wait it out, so a longer one only slows them.

type unsignedRecoveryFixture struct {
	storeFixture
	execution *Execution
}

// The requeue announces nothing: no event says a payout went back to queued.
func TestRecoverExpiredUnsignedClaimUsesDatabaseClockAndSendsNoEvent(t *testing.T) {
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

	assertUnsignedRecoveryStatus(t, fixture, "queued", 0)

	if err := fixture.store.recoverExpiredUnsignedClaimAllNetworks(t.Context(), "unsigned-recovery-worker"); err != nil {
		t.Fatalf("replayed unsigned recovery: %v", err)
	}
	assertUnsignedRecoveryStatus(t, fixture, "queued", 0)
}

func TestTheRuntimeRoleRequeuesAnExpiredUnsignedClaim(t *testing.T) {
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
	assertUnsignedRecoveryStatus(t, fixture, "queued", 0)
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
	assertUnsignedRecoveryStatus(t, fixture, "queued", 0)
}

// The lane only requeues a claim's last attempt; the reaper fails it, keeping why that attempt ended.
func TestAnExpiredUnsignedClaimOnItsLastAttemptIsTheReapersToFail(t *testing.T) {
	t.Parallel()
	fixture := seedUnsignedRecoveryFixture(t, 1, unsignedRecoveryTestLease)
	waitForRecoveryLeaseExpiry(t, fixture.db, fixture.execution.Lease.WithdrawalID)
	if err := fixture.store.recoverExpiredUnsignedClaimAllNetworks(t.Context(), "exhausted-unsigned-recovery"); err != nil {
		t.Fatalf("recover exhausted unsigned claim: %v", err)
	}
	assertUnsignedRecoveryStatus(t, fixture, "queued", 0)

	reaper, err := withdrawalreaper.NewStore(fixture.db)
	if err != nil {
		t.Fatal(err)
	}
	if failed, err := reaper.FailExhausted(t.Context(), []uuid.UUID{fixture.blockchainID}, 10); err != nil || failed != 1 {
		t.Fatalf("the reaper failed %d payouts (%v), want the spent one", failed, err)
	}
	var row struct {
		Outcome string `gorm:"column:outcome"`
		Failure string `gorm:"column:failure"`
	}
	if err := fixture.db.Raw(`
		SELECT withdrawal.status || '/' || withdrawal.failure_code || '/' || withdrawal.last_error AS outcome,
		       (SELECT event.payload->>'failure' FROM outbox_events AS event
		         WHERE event.aggregate_id = withdrawal.id::text AND event.event_type = 'payout.failed') AS failure
		  FROM withdrawals AS withdrawal WHERE withdrawal.id = ?
	`, fixture.execution.Lease.WithdrawalID).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	if want := "failed/attempts_exhausted/" + unsignedClaimExpiredCode; row.Outcome != want ||
		!strings.Contains(row.Failure, `"code": "attempts_exhausted"`) {
		t.Fatalf("the spent claim = %s with failure %s, want %s announced as attempts_exhausted", row.Outcome,
			row.Failure, want)
	}
	assertUnsignedRecoveryStatus(t, fixture, "failed", 1)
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
	// Excludes payout.queued, which the trigger emits at creation.
	var count int64
	if err := fixture.db.Model(&models.OutboxEvent{}).
		Where("aggregate_id = ? AND event_type <> 'payout.queued'",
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
	// The payout's events past its payout.queued: a requeue announces nothing, a failure its payout.failed.
	var count int64
	if err := fixture.db.Model(&models.OutboxEvent{}).
		Where("aggregate_type = 'withdrawal' AND aggregate_id = ? AND event_type <> 'payout.queued'",
			fixture.execution.Lease.WithdrawalID.String()).
		Count(&count).Error; err != nil {
		t.Fatalf("count unsigned recovery events: %v", err)
	}
	if count != eventCount {
		t.Fatalf("unsigned recovery event count = %d, want %d", count, eventCount)
	}
}
