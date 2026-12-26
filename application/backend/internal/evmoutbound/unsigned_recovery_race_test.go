package evmoutbound

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The advisory key that pauses the preparation's COMMIT.
const racePauseCommitKey = 7_774_301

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
	prepared := make(chan error, 1)
	go func() {
		_, err := fixture.store.PrepareSignedAttempt(context.Background(), execution.Lease,
			testWallet(t, strings.Repeat("1", 64)), SignedAttemptEstimate{
				ObservedPendingNonce: 7,
				GasLimit:             65_000, MaxPriorityFeePerGas: big.NewInt(1_000_000_000),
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
			if recoveryErr != nil {
				t.Fatalf("the recovery answered %v for a claim that signed during its lock", recoveryErr)
			}
			want := map[string]string{
				"payout.status": "signing", "payout.attempt_count": "1", "nonce.status": "signed", "count.intents": "1",
				"count.holds": "2", "count.attempts": "1", "last.status": "started", "count.cases": "0",
				"count.failed_events": "0",
			}
			requirePayoutRows(t, fixture.db, withdrawalID, "after the race", want)

			// The next pass, in Worker.RecoverExpired's order.
			networks := []uuid.UUID{fixture.blockchainID}
			if err := fixture.store.RecoverExpiredPreparedAttemptForNetworks(t.Context(), "recoverer", networks); err != nil {
				t.Fatalf("the next prepared pass: %v", err)
			}
			if err := fixture.store.RecoverExpiredUnsignedClaimForNetworks(t.Context(), "recoverer", networks); err != nil {
				t.Fatalf("the next unsigned pass: %v", err)
			}
			want["nonce.status"], want["last.status"], want["count.cases"] = "reconciliation_required", "ambiguous", "1"
			requirePayoutRows(t, fixture.db, withdrawalID, "after the next passes", want)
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
		if _, err := fixture.store.PrepareSignedAttempt(t.Context(), execution.Lease,
			testWallet(t, strings.Repeat("1", 64)), SignedAttemptEstimate{
				ObservedPendingNonce: 7,
				GasLimit:             65_000, MaxPriorityFeePerGas: big.NewInt(1_000_000_000),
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
		requirePayoutRows(t, db, payout, "after two passes",
			map[string]string{"payout.status": "signing", "count.cases": "1"})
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

// Every way a signing payout can go back unsent.
var unsentMoves = map[string]string{
	"queued, its attempt back": `UPDATE withdrawals SET status = 'queued', attempt_count = attempt_count - 1,
		next_attempt_at = clock_timestamp(), lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		last_error = 'unsigned_claim_lease_expired', last_error_at = clock_timestamp()
		WHERE id = ? AND status = 'signing'`,
	"queued": `UPDATE withdrawals SET status = 'queued', next_attempt_at = clock_timestamp(), lease_owner = NULL,
		lease_acquired_at = NULL, lease_expires_at = NULL, last_error = 'unsigned_claim_lease_expired',
		last_error_at = clock_timestamp() WHERE id = ? AND status = 'signing'`,
	"failed": `UPDATE withdrawals SET status = 'failed', next_attempt_at = NULL, lease_owner = NULL,
		lease_acquired_at = NULL, lease_expires_at = NULL, failure_code = 'attempts_exhausted',
		failure_message = 'every delivery attempt was spent',
		completed_at = clock_timestamp() WHERE id = ? AND status = 'signing'`,
}

// Refused whoever writes it; the same statement passes for a claim that allocated nothing.
func TestAnEVMPayoutHoldingALiveNonceCannotLeaveSigningUnsent(t *testing.T) {
	fixture := seedRecoveryPreparedFixture(t, recoveryTestLease)
	signed := fixture.prepared.WithdrawalID
	for status, move := range unsentMoves {
		testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			testutil.RequireRefusal(t, runtime.Exec(move, signed).Error, "23514",
				"an EVM payout holding a live nonce cannot leave signing unsent", "signing -> "+status)
		})
	}
	requirePayoutRows(t, fixture.db, signed, "after the refusals",
		map[string]string{"payout.status": "signing", "nonce.status": "signed"})

	for status, move := range unsentMoves {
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

// None of the nonce's four live states lets its payout go back unsent.
func TestAnEVMPayoutCannotLeaveSigningUnsentInAnyLiveStateOfItsNonce(t *testing.T) {
	fixture := seedUnsignedRecoveryFixture(t, 10, time.Minute)
	withdrawalID := fixture.execution.Lease.WithdrawalID
	allocationID := addNonceAllocation(t, fixture.storeFixture, fixture.execution.Lease)
	for _, state := range []struct{ name, reach string }{
		{name: "allocated"},
		{name: "signed", reach: "status = 'signed', signed_at = clock_timestamp()"},
		{name: "broadcast", reach: "status = 'broadcast', broadcast_at = clock_timestamp()"},
		{name: "reconciliation_required", reach: "status = 'reconciliation_required'"},
	} {
		if state.reach != "" {
			testutil.MustExec(t, fixture.db, "UPDATE evm_nonce_allocations SET "+state.reach+
				", updated_at = clock_timestamp() WHERE id = ?", allocationID)
		}
		requirePayoutRows(t, fixture.db, withdrawalID, state.name, map[string]string{"nonce.status": state.name})
		for status, move := range unsentMoves {
			testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				testutil.RequireRefusal(t, runtime.Exec(move, withdrawalID).Error, "23514",
					"an EVM payout holding a live nonce cannot leave signing unsent",
					"signing -> "+status+" on a nonce "+state.name)
			})
		}
	}
}
