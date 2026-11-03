package walletallocation

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"fiatless/internal/testutil"

	"github.com/jackc/pgx/v5/pgconn"
)

// A restored database would hand out again the indexes it issued after its point: no address while a recovery is open.
func TestARecoveryHoldsNewDepositAddressesUntilItIsAccepted(t *testing.T) {
	fixture := newWorkerFixture(t)
	jobID := fixture.seedJob(t, "test_address", 3, databaseTime(time.Now()))
	worker, _ := newFixtureWorker(t, fixture, "test_address", defaultConfig(), managerCreate(fixture.manager))
	accept := testutil.OpenRecoveryHold(t, fixture.db)

	processed, err := worker.RunOnce(context.Background())
	if err != nil || processed {
		t.Fatalf("allocation during the recovery: processed=%v err=%v", processed, err)
	}
	var state string
	if err := fixture.db.Raw(`SELECT status || '/' || attempt_count FROM deposit_wallets WHERE id = ?`, jobID).
		Scan(&state).Error; err != nil || state != "queued/0" {
		t.Fatalf("the held request is %s (%v), want queued with no attempt spent", state, err)
	}
	// The fence behind the gate.
	claim := fixture.db.Exec(`
		UPDATE deposit_wallets SET status = 'allocating', attempt_count = attempt_count + 1, next_attempt_at = NULL,
		       lease_owner = 'a-worker', lease_acquired_at = clock_timestamp(),
		       lease_expires_at = clock_timestamp() + interval '1 minute', last_attempt_at = clock_timestamp()
		 WHERE id = ?`, jobID).Error
	var pgErr *pgconn.PgError
	if !errors.As(claim, &pgErr) || pgErr.Code != "55000" ||
		!strings.Contains(pgErr.Message, "deposit_wallets ") ||
		!strings.Contains(pgErr.Message, "waits while a point-in-time recovery is open") {
		t.Fatalf("a claim past the gate = %v, want the recovery hold's refusal", claim)
	}

	accept()
	processed, err = worker.RunOnce(context.Background())
	if err != nil || !processed {
		t.Fatalf("allocation after the recovery: processed=%v err=%v", processed, err)
	}
	if err := fixture.db.Raw(`SELECT status FROM deposit_wallets WHERE id = ?`, jobID).Scan(&state).Error; err != nil ||
		state != "active" {
		t.Fatalf("the request is %s (%v) after the recovery", state, err)
	}
}
