package bitcoinoutbound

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

// No consolidation is claimed while a point-in-time recovery is open, past the gate neither.
func TestABitcoinConsolidationIsNotClaimedWhileARecoveryIsOpen(t *testing.T) {
	fixture := newOutboundFixture(t)
	ctx := context.Background()
	fixture.fundDeposit(t, 21, "0x"+strings.Repeat("a1", 32), 0, 400_000)
	worker := fixture.sweepWorker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10})
	if err := worker.OpenSweep(ctx, fixture.sweepNetwork(), fixture.sweepSettings()); err != nil {
		t.Fatalf("open a sweep: %v", err)
	}
	networks := []uuid.UUID{fixture.blockchainID}
	accept := testutil.OpenRecoveryHold(t, fixture.db)
	if run, err := fixture.store.ClaimSweep(ctx, "sweep-worker", networks, time.Hour); !errors.Is(err, ErrNoSweepWork) {
		t.Fatalf("claim during the recovery = %+v, %v, want ErrNoSweepWork", run, err)
	}
	claim := fixture.db.Exec(`
		UPDATE bitcoin_sweep_runs
		   SET status = 'signing', next_attempt_at = NULL, lease_owner = 'another-worker',
		       lease_acquired_at = clock_timestamp(), lease_expires_at = clock_timestamp() + interval '1 hour',
		       lease_fencing_token = lease_fencing_token + 1, attempt_count = attempt_count + 1,
		       last_attempt_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE blockchain_id = ? AND status = 'queued'`, fixture.blockchainID).Error
	var pgErr *pgconn.PgError
	if !errors.As(claim, &pgErr) || pgErr.Code != "55000" ||
		!strings.Contains(pgErr.Message, "bitcoin_sweep_runs ") ||
		!strings.Contains(pgErr.Message, "waits while a point-in-time recovery is open") {
		t.Fatalf("a claim past the gate = %v, want the recovery hold's refusal", claim)
	}
	accept()
	if run, err := fixture.store.ClaimSweep(ctx, "sweep-worker", networks, time.Hour); err != nil || run == nil {
		t.Fatalf("claim after the recovery = %+v, %v", run, err)
	}
}
