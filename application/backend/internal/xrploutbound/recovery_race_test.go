package xrploutbound

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// Advisory keys that pause the signing's COMMIT and the recovery's lock statement.
const (
	racePauseCommitKey   = 7_774_311
	racePauseRecoveryKey = 7_774_312
)

// At head the lock's snapshot read "died before signing": holds released, payout requeued, the bytes then submitted.
func TestASigningCommittedDuringTheRecoveryLockIsNotStranded(t *testing.T) {
	f := newFixture(t)
	mustExec(t, f.db, fmt.Sprintf(`
		CREATE FUNCTION race_pause_commit() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN PERFORM pg_advisory_xact_lock_shared(%d); RETURN NULL; END $$`, racePauseCommitKey))
	mustExec(t, f.db, `
		CREATE CONSTRAINT TRIGGER race_pause_commit AFTER INSERT ON outbound_broadcast_attempts
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION race_pause_commit()`)
	// The recovery runs as the runtime role, so only its reads of withdrawals pause, after its snapshot.
	mustExec(t, f.db, fmt.Sprintf(`
		CREATE FUNCTION race_pause_read() RETURNS boolean LANGUAGE plpgsql AS $$
		BEGIN PERFORM pg_advisory_xact_lock_shared(%d); RETURN TRUE; END $$`, racePauseRecoveryKey))
	mustExec(t, f.db, `GRANT EXECUTE ON FUNCTION race_pause_read() TO fiatless_runtime`)
	mustExec(t, f.db, `ALTER TABLE withdrawals ENABLE ROW LEVEL SECURITY`)
	mustExec(t, f.db, `CREATE POLICY race_pause ON withdrawals TO fiatless_runtime
		USING (race_pause_read()) WITH CHECK (TRUE)`)
	runtime, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, f.db, testutil.PostgresRuntimeRole)),
		&gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if pool, err := runtime.DB(); err == nil {
			_ = pool.Close()
		}
	})
	recoverer, err := NewStore(runtime)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := f.db.DB()
	if err != nil {
		t.Fatal(err)
	}
	holder, err := pool.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = holder.Close() })
	lock := func(sql string, key int64) {
		t.Helper()
		if _, err := holder.ExecContext(context.Background(), sql, key); err != nil {
			t.Fatalf("%s %d: %v", sql, key, err)
		}
	}
	waiters := func(want int64, done <-chan error, what string) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			if got := f.scalar(t, `SELECT count(*)::text FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
				AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`); got == fmt.Sprint(want) {
				return
			}
			if len(done) > 0 || time.Now().After(deadline) {
				t.Fatalf("%s never reached its pause", what)
			}
		}
	}
	lock(`SELECT pg_advisory_lock($1)`, racePauseCommitKey)
	lock(`SELECT pg_advisory_lock($1)`, racePauseRecoveryKey)

	networks := []uuid.UUID{f.blockchainID}
	execution, err := f.store.Claim(context.Background(), "worker-1", networks, crashLease)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	signed := make(chan error, 1)
	go func() {
		_, err := f.store.PrepareSignedTransaction(context.Background(), execution.Lease, f.signer, f.request(7, 1000))
		signed <- err
	}()
	waiters(1, signed, "the signing's commit")
	f.awaitLeaseExpiry(t)
	recovered := make(chan error, 1)
	go func() {
		recovered <- recoverer.Recover(context.Background(), "recovery-1", networks, 0, untouchedTreasury)
	}()
	waiters(2, recovered, "the recovery's lock statement")

	lock(`SELECT pg_advisory_unlock($1)`, racePauseCommitKey)
	if err := <-signed; err != nil {
		t.Fatalf("the signing did not commit: %v", err)
	}
	lock(`SELECT pg_advisory_unlock($1)`, racePauseRecoveryKey)
	if err := <-recovered; !errors.Is(err, ErrNothingToRecover) {
		t.Fatalf("recovery = %v, want ErrNothingToRecover; payout %s with %s active holds", err, f.status(t),
			f.activeHolds(t))
	}
	if status, holds := f.status(t), f.activeHolds(t); status != "signing" || holds != "2" {
		t.Fatalf("payout %s with %s active holds, want signing with both: its bytes may still land", status, holds)
	}
	// The next pass sees the signing at its lock, and its open window keeps it parked.
	if err := recoverer.Recover(context.Background(), "recovery-1", networks, 0, untouchedTreasury); !errors.Is(err, ErrNothingToRecover) {
		t.Fatalf("the next pass = %v, want ErrNothingToRecover", err)
	}
	if status, holds := f.status(t), f.activeHolds(t); status != "signing" || holds != "2" {
		t.Fatalf("after the next pass: payout %s with %s active holds", status, holds)
	}
}
