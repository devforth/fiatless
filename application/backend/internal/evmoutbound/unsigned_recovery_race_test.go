package evmoutbound

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The advisory key that pauses the preparation's COMMIT.
const racePauseCommitKey = 7_774_301

type racedPayout struct {
	Status        string  `gorm:"column:status"`
	Attempts      int     `gorm:"column:attempt_count"`
	Allocation    *string `gorm:"column:allocation"`
	Intents       int64   `gorm:"column:intents"`
	ActiveHolds   int64   `gorm:"column:active_holds"`
	Attempt       *string `gorm:"column:attempt"`
	Cases         int64   `gorm:"column:cases"`
	FailureEvents int64   `gorm:"column:failure_events"`
}

func (p racedPayout) String() string {
	deref := func(value *string) string {
		if value == nil {
			return "-"
		}
		return *value
	}
	return fmt.Sprintf("payout=%s attempts=%d allocation=%s intents=%d holds=%d attempt=%s cases=%d "+
		"failure_events=%d", p.Status, p.Attempts, deref(p.Allocation), p.Intents, p.ActiveHolds,
		deref(p.Attempt), p.Cases, p.FailureEvents)
}

func loadRacedPayout(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) racedPayout {
	t.Helper()
	var payout racedPayout
	if err := db.Raw(`
		SELECT withdrawal.status, withdrawal.attempt_count,
		       (SELECT status FROM evm_nonce_allocations WHERE withdrawal_id = withdrawal.id) AS allocation,
		       (SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = withdrawal.id) AS intents,
		       (SELECT count(*) FROM withdrawal_reservations
		         WHERE withdrawal_id = withdrawal.id AND status = 'active') AS active_holds,
		       (SELECT string_agg(status, ',') FROM outbound_broadcast_attempts
		         WHERE withdrawal_id = withdrawal.id) AS attempt,
		       (SELECT count(*) FROM outbound_reconciliation_cases WHERE withdrawal_id = withdrawal.id) AS cases,
		       (SELECT count(*) FROM outbox_events WHERE aggregate_id = withdrawal.id::text
		           AND event_type = 'payout.failed') AS failure_events
		  FROM withdrawals AS withdrawal WHERE withdrawal.id = ?`, withdrawalID).Scan(&payout).Error; err != nil {
		t.Fatal(err)
	}
	return payout
}

// Waits for want sessions blocked on advisory locks; done failing early means the paused party never got there.
func waitForAdvisoryWaiters(t *testing.T, db *gorm.DB, want int64, done <-chan error, what string) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		var waiting int64
		if err := db.Raw(`SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND wait_event = 'advisory'`).
			Scan(&waiting).Error; err != nil {
			t.Fatal(err)
		}
		if waiting >= want {
			return
		}
		if len(done) > 0 || time.Now().After(deadline) {
			t.Fatalf("%s never reached its pause (%d waiting)", what, waiting)
		}
	}
}

// What the recovery's lock statement read before evidence committed: the write must decide, not the read.
func staleUnsignedCandidate(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) expiredUnsignedClaimCandidate {
	t.Helper()
	var candidate expiredUnsignedClaimCandidate
	if err := db.Raw(`
		SELECT id AS withdrawal_id, blockchain_id, chain_asset_id, lease_fencing_token, clock_timestamp() AS database_now
		  FROM withdrawals WHERE id = ? AND status = 'signing' AND lease_expires_at <= clock_timestamp()`,
		withdrawalID).Scan(&candidate).Error; err != nil || candidate.WithdrawalID != withdrawalID {
		t.Fatalf("read the expired claim: %+v, %v", candidate, err)
	}
	return candidate
}

func requeueStaleCandidate(db *gorm.DB, candidate expiredUnsignedClaimCandidate) error {
	return db.Transaction(func(tx *gorm.DB) error { return requeueExpiredUnsignedClaim(tx, candidate) })
}

func holdAdvisoryLocks(t *testing.T, db *gorm.DB) func(sql string, key int64) {
	t.Helper()
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	holder, err := pool.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = holder.Close() })
	return func(sql string, key int64) {
		t.Helper()
		if _, err := holder.ExecContext(context.Background(), sql, key); err != nil {
			t.Fatalf("%s %d: %v", sql, key, err)
		}
	}
}

// A preparation's COMMIT, held past its lease by a deferred trigger, lands inside a recovery statement's snapshot.
func raceUnsignedRecoveryAgainstPreparation(t *testing.T, maxAttempts int) (preparationFixture, uuid.UUID, error) {
	t.Helper()
	fixture := seedPreparationFixture(t)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
	testutil.MustExec(t, fixture.db, `UPDATE withdrawals SET max_attempts = ? WHERE id = ?`, maxAttempts, withdrawalID)
	fundPreparationAccount(t, fixture, fixture.tokenAssetID, "100")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "2")
	seedNonceCursor(t, fixture, 7)
	testutil.MustExec(t, fixture.db, fmt.Sprintf(`
		CREATE FUNCTION race_pause_commit() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN PERFORM pg_advisory_xact_lock_shared(%d); RETURN NULL; END $$`, racePauseCommitKey))
	testutil.MustExec(t, fixture.db, `
		CREATE CONSTRAINT TRIGGER race_pause_commit AFTER INSERT ON outbound_broadcast_attempts
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION race_pause_commit()`)
	lock := holdAdvisoryLocks(t, fixture.db)
	lock(`SELECT pg_advisory_lock($1)`, racePauseCommitKey)

	execution := claimPreparationWithdrawal(t, fixture, withdrawalID, 4*time.Second)
	position := int64(12345)
	prepared := make(chan error, 1)
	go func() {
		_, err := fixture.store.PrepareSignedAttempt(context.Background(), execution.Lease,
			testWallet(t, strings.Repeat("1", 64)), SignedAttemptEstimate{
				ObservedPendingNonce: 7, ObservedBlockPosition: &position,
				GasLimit: 65_000, MaxPriorityFeePerGas: big.NewInt(1_000_000_000),
				MaxFeePerGas: big.NewInt(3_000_000_000), ProviderID: preparationProviderID,
			})
		prepared <- err
	}()
	waitForAdvisoryWaiters(t, fixture.db, 1, prepared, "the preparation's commit")
	sleepOutRecoveryLease(t, fixture.db, withdrawalID)

	stale := staleUnsignedCandidate(t, fixture.db, withdrawalID)
	lock(`SELECT pg_advisory_unlock($1)`, racePauseCommitKey)
	if err := <-prepared; err != nil {
		t.Fatalf("the preparation did not commit: %v", err)
	}
	recoveryErr := requeueStaleCandidate(fixture.db, stale)
	testutil.MustExec(t, fixture.db, `DROP TRIGGER race_pause_commit ON outbound_broadcast_attempts`)
	return fixture, withdrawalID, recoveryErr
}

// Seen where the recovery writes: the payout keeps signing, unannounced, and the next pass opens its case.
func TestAPreparationCommittingDuringTheUnsignedRecoveryKeepsItsPayoutSigning(t *testing.T) {
	for _, maxAttempts := range []int{10, 1} {
		t.Run(fmt.Sprintf("max_attempts=%d", maxAttempts), func(t *testing.T) {
			fixture, withdrawalID, recoveryErr := raceUnsignedRecoveryAgainstPreparation(t, maxAttempts)
			after := loadRacedPayout(t, fixture.db, withdrawalID)
			if recoveryErr != nil {
				t.Fatalf("the recovery answered %v for a claim that signed during its lock; %s", recoveryErr, after)
			}
			want := "payout=signing attempts=1 allocation=signed intents=1 holds=2 attempt=started cases=0 " +
				"failure_events=0"
			if after.String() != want {
				t.Fatalf("after the race: %s, want %s", after, want)
			}

			// The next pass, in Worker.RecoverExpired's order.
			networks := []uuid.UUID{fixture.blockchainID}
			if err := fixture.store.RecoverExpiredPreparedAttemptForNetworks(t.Context(), "recoverer", networks); err != nil {
				t.Fatalf("the next prepared pass: %v", err)
			}
			if err := fixture.store.RecoverExpiredUnsignedClaimForNetworks(t.Context(), "recoverer", networks); err != nil {
				t.Fatalf("the next unsigned pass: %v", err)
			}
			want = "payout=signing attempts=1 allocation=reconciliation_required intents=1 holds=2 attempt=ambiguous " +
				"cases=1 failure_events=0"
			if got := loadRacedPayout(t, fixture.db, withdrawalID); got.String() != want {
				t.Fatalf("after the next passes: %s, want %s", got, want)
			}
		})
	}
}

// The prepared recovery opens one case a pass; the network still waiting fails no unsigned recovery meanwhile.
func TestAPreparedAttemptWaitingItsTurnFailsNoRecoveryPass(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	var payouts []uuid.UUID
	var networks []uuid.UUID
	var store *Store
	for _, reference := range []string{"8453", "10"} {
		fixture := seedPreparationNetwork(t, db, reference)
		store = fixture.store
		withdrawalID := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
		fundPreparationAccount(t, fixture, fixture.tokenAssetID, "100")
		fundPreparationAccount(t, fixture, fixture.nativeAssetID, "2")
		seedNonceCursor(t, fixture, 7)
		execution, err := fixture.store.ClaimForNetworks(t.Context(), "evm-prepare-worker", recoveryTestLease,
			[]uuid.UUID{fixture.blockchainID})
		if err != nil || execution.Lease.WithdrawalID != withdrawalID {
			t.Fatalf("claim on %s: %v", reference, err)
		}
		position := int64(12345)
		if _, err := fixture.store.PrepareSignedAttempt(t.Context(), execution.Lease,
			testWallet(t, strings.Repeat("1", 64)), SignedAttemptEstimate{
				ObservedPendingNonce: 7, ObservedBlockPosition: &position,
				GasLimit: 65_000, MaxPriorityFeePerGas: big.NewInt(1_000_000_000),
				MaxFeePerGas: big.NewInt(3_000_000_000), ProviderID: preparationProviderID,
			}); err != nil {
			t.Fatalf("prepare on %s: %v", reference, err)
		}
		payouts, networks = append(payouts, withdrawalID), append(networks, fixture.blockchainID)
	}
	for _, payout := range payouts {
		sleepOutRecoveryLease(t, db, payout)
	}
	for pass := range 2 {
		// Worker.RecoverExpired's order.
		if err := store.RecoverExpiredPreparedAttemptForNetworks(t.Context(), "recoverer", networks); err != nil {
			t.Fatalf("pass %d, prepared recovery: %v", pass+1, err)
		}
		if err := store.RecoverExpiredUnsignedClaimForNetworks(t.Context(), "recoverer", networks); err != nil {
			t.Fatalf("pass %d, unsigned recovery: %v", pass+1, err)
		}
	}
	for _, payout := range payouts {
		if got := loadRacedPayout(t, db, payout); got.Status != "signing" || got.Cases != 1 {
			t.Fatalf("after two passes: %s, want signing with its case", got)
		}
	}
}

// A bare allocation, which the lane never writes alone, is not moved either, and the next pass names it.
func TestAnAllocationCommittingDuringTheUnsignedRecoveryKeepsItsPayoutSigning(t *testing.T) {
	fixture := seedUnsignedRecoveryFixture(t, 10, unsignedRecoveryTestLease)
	lease := fixture.execution.Lease
	writer := fixture.db.Begin()
	defer writer.Rollback()
	held := fixture.storeFixture
	held.db = writer
	allocationID := addNonceAllocation(t, held, lease)
	sleepOutRecoveryLease(t, fixture.db, lease.WithdrawalID)

	stale := staleUnsignedCandidate(t, fixture.db, lease.WithdrawalID)
	if err := writer.Commit().Error; err != nil {
		t.Fatalf("commit the nonce allocation: %v", err)
	}
	err := requeueStaleCandidate(fixture.db, stale)

	var allocation string
	if err := fixture.db.Raw(`SELECT status FROM evm_nonce_allocations WHERE id = ?`, allocationID).
		Scan(&allocation).Error; err != nil {
		t.Fatal(err)
	}
	if err != nil || allocation != "allocated" {
		t.Fatalf("recovery = %v, allocation %s; want nil and allocated", err, allocation)
	}
	assertUnsignedRecoveryStatus(t, fixture, "signing", 0)
	if err := fixture.store.recoverExpiredUnsignedClaimAllNetworks(t.Context(), "recoverer"); !errors.Is(err,
		ErrExpiredUnsignedClaimEvidence) {
		t.Fatalf("the next pass = %v, want ErrExpiredUnsignedClaimEvidence", err)
	}
	assertUnsignedRecoveryStatus(t, fixture, "signing", 0)
}

// Refused whoever writes it; the same statement passes for a claim that allocated nothing.
func TestAnEVMPayoutHoldingALiveNonceCannotLeaveSigningUnsent(t *testing.T) {
	fixture := seedRecoveryPreparedFixture(t, recoveryTestLease)
	signed := fixture.prepared.WithdrawalID
	moves := map[string]string{
		"queued": `UPDATE withdrawals SET status = 'queued', next_attempt_at = clock_timestamp(), lease_owner = NULL,
			lease_acquired_at = NULL, lease_expires_at = NULL, last_error = 'unsigned_claim_lease_expired',
			last_error_at = clock_timestamp() WHERE id = ? AND status = 'signing'`,
		"failed": `UPDATE withdrawals SET status = 'failed', next_attempt_at = NULL, lease_owner = NULL,
			lease_acquired_at = NULL, lease_expires_at = NULL, failure_code = 'attempts_exhausted',
			failure_message = 'every delivery attempt was spent', failure_retryable = FALSE,
			completed_at = clock_timestamp() WHERE id = ? AND status = 'signing'`,
	}
	for status, move := range moves {
		testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			testutil.RequireRefusal(t, runtime.Exec(move, signed).Error, "23514",
				"an EVM payout holding a live nonce cannot leave signing unsent", "signing -> "+status)
		})
	}
	if got := loadRacedPayout(t, fixture.db, signed); got.Status != "signing" || got.Allocation == nil ||
		*got.Allocation != "signed" {
		t.Fatalf("after the refusals: %s", got)
	}

	for status, move := range moves {
		// Claimed directly: the lane claims one payout per network at a time, and the signed one holds it.
		unsigned := createPreparationWithdrawal(t, fixture.preparationFixture, fixture.nativeAssetID, "0.01")
		testutil.MustExec(t, fixture.db, `
			UPDATE withdrawals SET status = 'signing', next_attempt_at = NULL, attempt_count = attempt_count + 1,
			       lease_fencing_token = lease_fencing_token + 1, last_attempt_at = clock_timestamp(),
			       lease_owner = 'direct-claim', lease_acquired_at = clock_timestamp(),
			       lease_expires_at = clock_timestamp() + interval '1 minute'
			 WHERE id = ? AND status = 'queued'`, unsigned)
		testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			result := runtime.Exec(move, unsigned)
			if result.Error != nil || result.RowsAffected != 1 {
				t.Fatalf("signing -> %s of a claim with no nonce: %d rows, %v", status, result.RowsAffected, result.Error)
			}
		})
	}
}
