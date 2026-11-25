package repositories_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

// One clock read: two clock_timestamp() calls can differ and break updated_at >= completed_at.
func completeSweepSessionRow(db *gorm.DB, sessionID uuid.UUID) error {
	return db.Exec(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		UPDATE evm_sweep_sessions AS session
		   SET completed_at = db_time.now, updated_at = db_time.now
		  FROM db_time
		 WHERE session.id = ?
	`, sessionID).Error
}

func requireSweepDatabaseRefusal(t *testing.T, err error, sqlState, message string) {
	t.Helper()
	var databaseError *pgconn.PgError
	if !errors.As(err, &databaseError) {
		t.Fatalf("error = %v, want a database refusal carrying %q", err, message)
	}
	if databaseError.Code != sqlState ||
		!strings.Contains(databaseError.Message, message) {
		t.Fatalf("refused with %s %q, want %s naming %q",
			databaseError.Code, databaseError.Message, sqlState, message)
	}
}

func sweepSessionsForAsset(
	t *testing.T, db *gorm.DB, fixture outboundAssetFixture,
) int64 {
	t.Helper()
	return sweepScalar(t, db, `
		SELECT count(*) FROM evm_sweep_sessions
		 WHERE blockchain_id = ? AND chain_asset_id = ?
	`, fixture.BlockchainID, fixture.NativeAssetID)
}

// Plans every claimable session: a tick opens one per asset, so claiming once would plan an arbitrary one.
func planSweepSession(
	t *testing.T,
	store *evmsweep.Store,
	fixture outboundAssetFixture,
	owner string,
) {
	t.Helper()
	planned := 0
	for range 4 {
		lease, err := store.ClaimPlanningForNetworks(
			context.Background(), owner, time.Minute, []uuid.UUID{fixture.BlockchainID},
		)
		if errors.Is(err, evmsweep.ErrNoPlanningSession) {
			break
		}
		if err != nil {
			t.Fatalf("claim planning for %s: %v", owner, err)
		}
		page, err := store.AdvancePlanningPage(context.Background(), *lease, 10)
		if err != nil || !page.Completed {
			t.Fatalf("plan session for %s: page=%+v err=%v", owner, page, err)
		}
		planned++
	}
	if planned == 0 {
		t.Fatalf("%s planned no session at all", owner)
	}
}

func sweepSessionItems(
	t *testing.T, db *gorm.DB, sessionID uuid.UUID,
) map[uuid.UUID]models.EVMSweepItemStatus {
	t.Helper()
	var rows []struct {
		DepositWalletID uuid.UUID                 `gorm:"column:deposit_wallet_id"`
		Status          models.EVMSweepItemStatus `gorm:"column:status"`
	}
	if err := db.Raw(`
		SELECT deposit_wallet_id, status FROM evm_sweep_items WHERE session_id = ?
	`, sessionID).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	items := make(map[uuid.UUID]models.EVMSweepItemStatus, len(rows))
	for _, row := range rows {
		items[row.DepositWalletID] = row.Status
	}
	return items
}

func TestEVMSweepSessionsRepeatSoLaterWalletsAreSwept(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	networks := []uuid.UUID{fixture.BlockchainID}
	first := newSweepDepositWallet(t, db, fixture)
	firstSession := newQueuedSweepSession(t, db, fixture)
	store, err := evmsweep.NewStore(db, sweepPolicySet(t, fixture))
	if err != nil {
		t.Fatal(err)
	}
	// One session of an asset plans at a time: another is refused while the first is still queued.
	if _, err := store.QueueSession(
		context.Background(), evmsweep.QueueSessionRequest{
			BlockchainID: fixture.BlockchainID,
			ChainAssetID: fixture.NativeAssetID, RequestToken: uuid.New(),
			CreatedBy: "repeat-test",
		}); !errors.Is(err, evmsweep.ErrSessionConflict) {
		t.Fatalf("a second session over a queued one returned %v, want a conflict", err)
	}
	if sessions := sweepSessionsForAsset(t, db, fixture); sessions != 1 {
		t.Fatalf("sessions for the asset = %d, want 1", sessions)
	}
	planSweepSession(t, store, fixture, "repeat-planner-a")
	if items := sweepSessionItems(t, db, firstSession.ID); len(items) != 1 ||
		items[first.ID] != models.EVMSweepItemStatusQueued {
		t.Fatalf("first session items = %v, want the first wallet queued", items)
	}

	// A round draining for less than the quiet period holds the asset: the tick opens no second one.
	if err := store.QueueDueEVMSessions(
		context.Background(), "repeat-lane", networks); err != nil {
		t.Fatalf("the session tick failed over an open round: %v", err)
	}
	if sessions := sweepSessionsForAsset(t, db, fixture); sessions != 1 {
		t.Fatalf("the tick opened a second session over a working one (%d total)",
			sessions)
	}

	// Completing over a queued item would strand its balance: items are reservable only while planned.
	if completed, err := store.CompleteFinishedSessions(
		context.Background(), networks); err != nil || completed != 0 {
		t.Fatalf("completed %d sessions with a queued item (err=%v), want 0",
			completed, err)
	}
	requireSweepDatabaseRefusal(t,
		completeSweepSessionRow(db, firstSession.ID),
		"23514", "queued items may not be completed")

	if err := db.Exec(`
		UPDATE evm_sweep_items
		   SET status = 'skipped', skip_reason_code = 'below_minimum',
		       updated_at = clock_timestamp()
		 WHERE session_id = ? AND status = 'queued'
	`, firstSession.ID).Error; err != nil {
		t.Fatalf("skip the enrolled item: %v", err)
	}
	completed, err := store.CompleteFinishedSessions(context.Background(), networks)
	if err != nil || completed != 1 {
		t.Fatalf("completed %d finished sessions (err=%v), want 1", completed, err)
	}
	var closed models.EVMSweepSession
	if err := db.First(&closed, "id = ?", firstSession.ID).Error; err != nil {
		t.Fatal(err)
	}
	if closed.CompletedAt == nil ||
		closed.Status != models.EVMSweepSessionStatusPlanned {
		t.Fatalf("finished session = status %s completed_at %v",
			closed.Status, closed.CompletedAt)
	}
	if again, err := store.CompleteFinishedSessions(
		context.Background(), networks); err != nil || again != 0 {
		t.Fatalf("re-completed %d sessions (err=%v), want 0", again, err)
	}
	requireSweepDatabaseRefusal(t, db.Exec(`
		UPDATE evm_sweep_sessions SET completed_at = NULL, updated_at = clock_timestamp()
		 WHERE id = ?
	`, firstSession.ID).Error,
		"55000", "completed EVM sweep sessions are immutable")

	second := newSweepDepositWallet(t, db, fixture)

	if err := store.QueueDueEVMSessions(
		context.Background(), "repeat-lane", networks); err != nil {
		t.Fatalf("the session tick failed after a round finished: %v", err)
	}
	var secondSession models.EVMSweepSession
	if err := db.Where(
		"blockchain_id = ? AND chain_asset_id = ? AND id <> ?",
		fixture.BlockchainID, fixture.NativeAssetID,
		firstSession.ID,
	).Take(&secondSession).Error; err != nil {
		t.Fatalf("the lane opened no second session for a finished asset: %v", err)
	}
	planSweepSession(t, store, fixture, "repeat-planner-b")

	queued := sweepQueuedWalletsSince(t, db, firstSession.ID)
	if !queued[second.ID] {
		t.Fatalf("the wallet created after the first session is not queued in the "+
			"second round (queued = %v)", queued)
	}
	if !queued[first.ID] {
		t.Fatalf("the first wallet is not queued in the second round (queued = %v)",
			queued)
	}
	if items := sweepSessionItems(t, db, secondSession.ID); len(items) != 2 {
		t.Fatalf("the second native session enrolled %d wallets, want both "+
			"considered (items = %v)", len(items), items)
	}
}

func sweepQueuedWalletsSince(
	t *testing.T, db *gorm.DB, excludeSessionID uuid.UUID,
) map[uuid.UUID]bool {
	t.Helper()
	var ids []uuid.UUID
	if err := db.Raw(`
		SELECT DISTINCT deposit_wallet_id FROM evm_sweep_items
		 WHERE session_id <> ? AND status = 'queued'
	`, excludeSessionID).Scan(&ids).Error; err != nil {
		t.Fatal(err)
	}
	queued := make(map[uuid.UUID]bool, len(ids))
	for _, id := range ids {
		queued[id] = true
	}
	return queued
}

// Completing it would let a second session plan the address while the first transaction is still landing.
func TestEVMSweepSessionCompletionRefusesLiveMoney(t *testing.T) {
	t.Parallel()
	fixture := newPreparedNativeFixture(t)

	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE id = ? AND status = 'active'
	`, fixture.reservation.ID); got != 1 {
		t.Fatal("the fixture holds no active fee reservation, so it proves nothing")
	}
	requireSweepDatabaseRefusal(t,
		completeSweepSessionRow(fixture.db, fixture.session.ID),
		"23514", "active fee hold may not be completed")

	store, err := evmsweep.NewStore(fixture.db, sweepPolicySet(t, fixture.asset))
	if err != nil {
		t.Fatal(err)
	}
	if completed, err := store.CompleteFinishedSessions(
		context.Background(), []uuid.UUID{fixture.asset.BlockchainID},
	); err != nil || completed != 0 {
		t.Fatalf("completed %d sessions holding money in flight (err=%v), want 0",
			completed, err)
	}
}
