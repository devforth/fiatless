package evmsweep

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

// A restored database may plan a sweep on balances its old self already moved: no leg is claimed while a recovery
// is open, and a lapsed lease is not re-taken past the gate either.
func TestASweepLegIsNotClaimedWhileARecoveryIsOpen(t *testing.T) {
	t.Parallel()
	f := newXRPLSweepFixture(t)
	ctx := context.Background()
	f.enrol(t)
	if err := f.worker.ReserveNext(ctx); err != nil {
		t.Fatalf("reserve the XRP consolidation: %v", err)
	}
	networks := []uuid.UUID{f.blockchainID}
	accept := testutil.OpenRecoveryHold(t, f.db)
	if lease, err := f.executions.ClaimPreparation(ctx, xrplSweepFixtureOwner, 2*time.Minute, networks); !errors.Is(
		err, ErrNoPreparation) || lease != nil {
		t.Fatalf("claim during the recovery: lease=%v err=%v, want ErrNoPreparation", lease, err)
	}
	accept()
	lease, err := f.executions.ClaimPreparation(ctx, xrplSweepFixtureOwner, time.Millisecond, networks)
	if err != nil || lease == nil {
		t.Fatalf("claim after the recovery: lease=%v err=%v", lease, err)
	}
	time.Sleep(50 * time.Millisecond)
	testutil.OpenRecoveryHold(t, f.db)
	// The lapsed-lease re-claim claimPreparationExecution makes, past the gate.
	reclaim := f.db.Exec(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		UPDATE evm_sweep_leg_executions AS execution
		   SET lease_owner = 'another-preparer', lease_acquired_at = db_time.now,
		       lease_expires_at = db_time.now + interval '1 minute',
		       lease_fencing_token = execution.lease_fencing_token + 1, attempt_count = execution.attempt_count + 1,
		       last_attempt_at = db_time.now, failure_code = NULL, updated_at = db_time.now
		  FROM db_time
		 WHERE execution.id = ? AND execution.status = 'signing' AND execution.lease_expires_at <= db_time.now`,
		lease.ExecutionID).Error
	var pgErr *pgconn.PgError
	if !errors.As(reclaim, &pgErr) || pgErr.Code != "55000" ||
		!strings.Contains(pgErr.Message, "evm_sweep_leg_executions ") ||
		!strings.Contains(pgErr.Message, "waits while a point-in-time recovery is open") {
		t.Fatalf("a re-claim past the gate = %v, want the recovery hold's refusal", reclaim)
	}
}
