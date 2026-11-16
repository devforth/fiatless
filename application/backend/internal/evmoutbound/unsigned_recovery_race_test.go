package evmoutbound

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strings"
	"testing"
	"time"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Advisory keys that pause the preparation's COMMIT and the recovery's lock statement.
const (
	racePauseCommitKey   = 7_774_301
	racePauseRecoveryKey = 7_774_302
)

type racedPayout struct {
	Status        string  `gorm:"column:status"`
	Attempts      int     `gorm:"column:attempt_count"`
	Allocation    *string `gorm:"column:allocation"`
	Intents       int64   `gorm:"column:intents"`
	ActiveHolds   int64   `gorm:"column:active_holds"`
	Attempt       *string `gorm:"column:attempt"`
	Cases         int64   `gorm:"column:cases"`
	RetryEvents   int64   `gorm:"column:retry_events"`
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
		"retry_events=%d failure_events=%d", p.Status, p.Attempts, deref(p.Allocation), p.Intents, p.ActiveHolds,
		deref(p.Attempt), p.Cases, p.RetryEvents, p.FailureEvents)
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
		           AND event_type = 'withdrawal.retry_scheduled') AS retry_events,
		       (SELECT count(*) FROM outbox_events WHERE aggregate_id = withdrawal.id::text
		           AND event_type IN ('withdrawal.failed', 'withdrawal.attempts_exhausted')) AS failure_events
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

// Pauses the recovery's statement after its snapshot, before its row lock, on every backend but except's.
func pauseUnsignedRecoveryStatement(t *testing.T, db *gorm.DB, except int64) (restore func()) {
	t.Helper()
	testutil.MustExec(t, db, `ALTER FUNCTION recovery_hold_open() RENAME TO race_recovery_hold_open`)
	testutil.MustExec(t, db, fmt.Sprintf(`
		CREATE FUNCTION recovery_hold_open() RETURNS boolean LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'public' AS $$
		BEGIN
			IF pg_backend_pid() <> %d THEN PERFORM pg_advisory_xact_lock_shared(%d); END IF;
			RETURN public.race_recovery_hold_open();
		END $$`, except, racePauseRecoveryKey))
	testutil.MustExec(t, db, `GRANT EXECUTE ON FUNCTION recovery_hold_open() TO PUBLIC`)
	return func() {
		testutil.MustExec(t, db, `DROP FUNCTION recovery_hold_open()`)
		testutil.MustExec(t, db, `ALTER FUNCTION race_recovery_hold_open() RENAME TO recovery_hold_open`)
	}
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
	var preparer int64
	if err := fixture.db.Raw(`SELECT pid FROM pg_locks WHERE locktype = 'advisory' AND NOT granted AND objid = ?
		AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`, racePauseCommitKey).
		Scan(&preparer).Error; err != nil || preparer == 0 {
		t.Fatalf("find the paused preparation: %d %v", preparer, err)
	}
	waitForRecoveryLeaseExpiry(t, fixture.db, withdrawalID)

	restore := pauseUnsignedRecoveryStatement(t, fixture.db, preparer)
	lock(`SELECT pg_advisory_lock($1)`, racePauseRecoveryKey)
	recovered := make(chan error, 1)
	go func() {
		recovered <- fixture.store.recoverExpiredUnsignedClaimAllNetworks(context.Background(), "racing-recovery")
	}()
	waitForAdvisoryWaiters(t, fixture.db, 2, recovered, "the recovery's statement")

	lock(`SELECT pg_advisory_unlock($1)`, racePauseCommitKey)
	if err := <-prepared; err != nil {
		t.Fatalf("the preparation did not commit: %v", err)
	}
	lock(`SELECT pg_advisory_unlock($1)`, racePauseRecoveryKey)
	recoveryErr := <-recovered

	restore()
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
				"retry_events=0 failure_events=0"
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
				"cases=1 retry_events=0 failure_events=0"
			if got := loadRacedPayout(t, fixture.db, withdrawalID); got.String() != want {
				t.Fatalf("after the next passes: %s, want %s", got, want)
			}
		})
	}
}

// A recovery hold committed after the unsigned recovery read none, before its write: the schema refuses the exhausted
// failure, the payout waits signing for the next pass, and the error names the hold, not only the lane.
func TestAHoldCommittedBeforeTheUnsignedRecoveryWritesIsNamedInItsError(t *testing.T) {
	const pauseKey = 7_774_303
	fixture := seedUnsignedRecoveryFixture(t, 1, unsignedRecoveryTestLease)
	id := fixture.execution.Lease.WithdrawalID
	waitForRecoveryLeaseExpiry(t, fixture.db, id)
	// Named to fire before withdrawals_recovery_hold: triggers on one event fire in name order.
	testutil.MustExec(t, fixture.db, fmt.Sprintf(`
		CREATE FUNCTION race_pause_exit() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.status IS DISTINCT FROM OLD.status THEN PERFORM pg_advisory_xact_lock_shared(%d); END IF;
			RETURN NEW;
		END $$`, pauseKey))
	testutil.MustExec(t, fixture.db, `CREATE TRIGGER aaaa_race_pause_exit BEFORE UPDATE ON withdrawals
		FOR EACH ROW EXECUTE FUNCTION race_pause_exit()`)
	advisory := holdAdvisoryLocks(t, fixture.db)
	advisory(`SELECT pg_advisory_lock($1)`, pauseKey)
	done := make(chan error, 1)
	go func() { done <- fixture.store.recoverExpiredUnsignedClaimAllNetworks(context.Background(), "racing") }()
	waitForAdvisoryWaiters(t, fixture.db, 1, done, "the unsigned recovery's write")
	accept := testutil.OpenRecoveryHold(t, fixture.db)
	advisory(`SELECT pg_advisory_unlock($1)`, pauseKey)
	err := <-done
	if !errors.Is(err, ErrUnsignedClaimRecoveryFailed) || !strings.Contains(err.Error(), "run fiatless recovery-status") {
		t.Fatalf("the refused recovery answered %v, want ErrUnsignedClaimRecoveryFailed naming recovery-status", err)
	}
	want := "payout=signing attempts=1 allocation=- intents=0 holds=0 attempt=- cases=0 retry_events=0 failure_events=0"
	if got := loadRacedPayout(t, fixture.db, id); got.String() != want {
		t.Fatalf("after the refused write: %s, want %s", got, want)
	}
	testutil.MustExec(t, fixture.db, `DROP TRIGGER aaaa_race_pause_exit ON withdrawals`)
	if err := fixture.store.recoverExpiredUnsignedClaimAllNetworks(t.Context(), "next"); err != nil {
		t.Fatalf("the next pass during the hold: %v", err)
	}
	if got := loadRacedPayout(t, fixture.db, id); got.Status != "queued" || got.FailureEvents != 0 {
		t.Fatalf("the next pass during the hold left %s, want it queued", got)
	}
	accept()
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
		waitForRecoveryLeaseExpiry(t, db, payout)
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
	waitForRecoveryLeaseExpiry(t, fixture.db, lease.WithdrawalID)

	restore := pauseUnsignedRecoveryStatement(t, fixture.db, 0)
	lock := holdAdvisoryLocks(t, fixture.db)
	lock(`SELECT pg_advisory_lock($1)`, racePauseRecoveryKey)
	recovered := make(chan error, 1)
	go func() {
		recovered <- fixture.store.recoverExpiredUnsignedClaimAllNetworks(context.Background(), "racing-recovery")
	}()
	waitForAdvisoryWaiters(t, fixture.db, 1, recovered, "the recovery's statement")
	if err := writer.Commit().Error; err != nil {
		t.Fatalf("commit the nonce allocation: %v", err)
	}
	lock(`SELECT pg_advisory_unlock($1)`, racePauseRecoveryKey)
	err := <-recovered
	restore()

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

// Refused whoever writes it, an older replica too; the same statement passes for a claim that allocated nothing.
func TestAnEVMPayoutHoldingALiveNonceCannotLeaveSigningUnsent(t *testing.T) {
	fixture := seedRecoveryPreparedFixture(t, recoveryTestLease)
	signed := fixture.prepared.WithdrawalID
	moves := map[string]string{
		"queued": `UPDATE withdrawals SET status = 'queued', next_attempt_at = clock_timestamp(), lease_owner = NULL,
			lease_acquired_at = NULL, lease_expires_at = NULL, last_error = 'unsigned_claim_lease_expired',
			last_error_at = clock_timestamp() WHERE id = ? AND status = 'signing'`,
		"failed": `UPDATE withdrawals SET status = 'failed', next_attempt_at = NULL, lease_owner = NULL,
			lease_acquired_at = NULL, lease_expires_at = NULL, failure_code = 'withdrawal_attempts_exhausted',
			failure_message = 'Withdrawal preparation attempts were exhausted.', failure_retryable = FALSE,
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

// An older release's stranded claim: the runbook lists it, and its repair hands it to the prepared recovery.
func TestTheRunbookPutsBackAClaimAnOlderReleaseMovedOutOfSigning(t *testing.T) {
	runbook, err := os.ReadFile("../../../../docs/runbooks/lane-backlog-alerts.md")
	if err != nil {
		t.Fatal(err)
	}
	block := func(marker string) string {
		start := strings.Index(string(runbook), marker)
		sql, _, found := strings.Cut(string(runbook)[max(start, 0):], "```")
		if start < 0 || !found {
			t.Fatalf("the runbook has no SQL block starting %q", marker)
		}
		return sql
	}
	list, restore := block("-- EVM payouts out of signing"), block("-- Put back the claim")
	if !strings.Contains(restore, "'<payout id>'") {
		t.Fatal("the repair names no payout to replace")
	}

	moves := []struct{ status, move string }{
		{"queued", `UPDATE withdrawals SET status = 'queued', next_attempt_at = clock_timestamp(), lease_owner = NULL,
			lease_acquired_at = NULL, lease_expires_at = NULL, last_error = 'unsigned_claim_lease_expired',
			last_error_at = clock_timestamp() WHERE id = ?`},
		{"failed", `UPDATE withdrawals SET status = 'failed', next_attempt_at = NULL, lease_owner = NULL,
			lease_acquired_at = NULL, lease_expires_at = NULL, failure_code = 'withdrawal_attempts_exhausted',
			failure_message = 'Withdrawal preparation attempts were exhausted.', failure_retryable = FALSE,
			completed_at = clock_timestamp(), last_error = 'withdrawal_attempts_exhausted',
			last_error_at = clock_timestamp() WHERE id = ?`},
	}
	for _, older := range moves {
		t.Run(older.status, func(t *testing.T) {
			fixture := seedRecoveryPreparedFixture(t, recoveryTestLease)
			id := fixture.prepared.WithdrawalID
			waitForRecoveryLeaseExpiry(t, fixture.db, id)
			// The move an older release's schema admitted.
			testutil.WithTriggersDisabled(t, fixture.db, "withdrawals", func(tx *gorm.DB) {
				testutil.MustExec(t, tx, older.move, id)
			})
			var listed []struct {
				ID         uuid.UUID `gorm:"column:id"`
				Repairable bool      `gorm:"column:repairable"`
			}
			if err := fixture.db.Raw(list).Scan(&listed).Error; err != nil {
				t.Fatalf("the runbook's list: %v", err)
			}
			if len(listed) != 1 || listed[0].ID != id || !listed[0].Repairable {
				t.Fatalf("the runbook lists %+v, want %s repairable", listed, id)
			}
			if err := fixture.store.recoverExpiredPreparedAttemptAllNetworks(t.Context(), "recoverer"); err != nil {
				t.Fatal(err)
			}
			if got := loadRacedPayout(t, fixture.db, id); got.Status != older.status || got.Cases != 0 {
				t.Fatalf("a lane took the stranded claim before the repair: %s", got)
			}

			if err := fixture.db.Exec(strings.ReplaceAll(restore, "'<payout id>'", "'"+id.String()+"'")).
				Error; err != nil {
				t.Fatalf("the runbook's repair: %v", err)
			}
			var still []struct {
				ID uuid.UUID `gorm:"column:id"`
			}
			if err := fixture.db.Raw(list).Scan(&still).Error; err != nil || len(still) != 0 {
				t.Fatalf("after the repair the runbook lists %v (%v)", still, err)
			}
			if err := fixture.store.recoverExpiredPreparedAttemptAllNetworks(t.Context(), "recoverer"); err != nil {
				t.Fatalf("the prepared recovery after the repair: %v", err)
			}
			want := "payout=signing attempts=1 allocation=reconciliation_required intents=1 holds=2 attempt=ambiguous " +
				"cases=1"
			if got := loadRacedPayout(t, fixture.db, id); !strings.HasPrefix(got.String(), want) {
				t.Fatalf("after the repair: %s, want %s", got, want)
			}
		})
	}

	// L26-09: rows no known writer leaves, which the prepared recovery would refuse on every pass. The list marks
	// them, and the repair leaves them as they are.
	for _, odd := range []struct{ name, table, move, change string }{
		{"two started attempts", "outbound_broadcast_attempts", moves[0].move, `
			INSERT INTO outbound_broadcast_attempts
			SELECT (jsonb_populate_record(NULL::outbound_broadcast_attempts, to_jsonb(attempt) ||
			        jsonb_build_object('id', gen_random_uuid(), 'attempt_token', gen_random_uuid(),
			                           'attempt_number', attempt.attempt_number + 1, 'worker_id', 'another-worker'))).*
			  FROM outbound_broadcast_attempts AS attempt WHERE attempt.withdrawal_id = ?`},
		{"a payout whose holds were given back", "withdrawal_reservations", moves[0].move, `
			UPDATE withdrawal_reservations SET status = 'released', release_reason_code = 'released_by_hand',
			       released_by = 'by-hand', terminal_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE withdrawal_id = ? AND status = 'active'`},
	} {
		t.Run(odd.name, func(t *testing.T) {
			fixture := seedRecoveryPreparedFixture(t, recoveryTestLease)
			id := fixture.prepared.WithdrawalID
			waitForRecoveryLeaseExpiry(t, fixture.db, id)
			testutil.WithTriggersDisabled(t, fixture.db, "withdrawals", func(tx *gorm.DB) {
				testutil.MustExec(t, tx, odd.move, id)
			})
			testutil.WithTriggersDisabled(t, fixture.db, odd.table, func(tx *gorm.DB) {
				testutil.MustExec(t, tx, odd.change, id)
			})
			before := loadRacedPayout(t, fixture.db, id)
			var listed []struct {
				ID         uuid.UUID `gorm:"column:id"`
				Repairable bool      `gorm:"column:repairable"`
			}
			if err := fixture.db.Raw(list).Scan(&listed).Error; err != nil || len(listed) != 1 || listed[0].ID != id ||
				listed[0].Repairable {
				t.Fatalf("the runbook lists %+v (%v), want %s not repairable", listed, err, id)
			}
			if err := fixture.db.Exec(strings.ReplaceAll(restore, "'<payout id>'", "'"+id.String()+"'")).
				Error; err != nil {
				t.Fatalf("the runbook's repair: %v", err)
			}
			if err := fixture.store.recoverExpiredPreparedAttemptAllNetworks(t.Context(), "recoverer"); err != nil {
				t.Fatalf("the prepared recovery after the repair: %v", err)
			}
			if after := loadRacedPayout(t, fixture.db, id); after.String() != before.String() {
				t.Fatalf("the repair moved a payout it was not written for: %s, was %s", after, before)
			}
		})
	}
}
