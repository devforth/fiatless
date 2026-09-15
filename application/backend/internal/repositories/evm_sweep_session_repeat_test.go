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

// completeSweepSessionRow is the raw write the lane's own completion performs,
// with none of its guards. It exists so the database's refusals can be observed
// directly: the app-side WHERE clause is only true of the writer that exists
// today, and the invariants it encodes are about money in flight.
// One clock read for both stamps, as the lane's own write does: two
// clock_timestamp() calls in one SET are evaluated in table-column order,
// updated_at before completed_at, and ck_evm_sweep_sessions_completion
// requires updated_at >= completed_at, so a microsecond between the two
// calls refused the row on three runs in five.
func completeSweepSessionRow(db *gorm.DB, sessionID uuid.UUID) error {
	return db.Exec(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		UPDATE evm_sweep_sessions AS session
		   SET completed_at = db_time.now, updated_at = db_time.now
		  FROM db_time
		 WHERE session.id = ?
	`, sessionID).Error
}

// requireSweepDatabaseRefusal asserts WHICH refusal fired. "some error" would
// pass on a typo'd column, a missing row or an unrelated constraint, all of
// which mean the guard under test never ran.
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

// sweepSessionsForAsset counts every session row ever written for one asset.
func sweepSessionsForAsset(
	t *testing.T, db *gorm.DB, fixture outboundAssetFixture,
) int64 {
	t.Helper()
	return sweepScalar(t, db, `
		SELECT count(*) FROM evm_sweep_sessions
		 WHERE project_id = ? AND blockchain_id = ? AND chain_asset_id = ?
	`, outboundDefaultProjectID, fixture.BlockchainID, fixture.NativeAssetID)
}

// planSweepSession takes every queued session through planning to 'planned',
// which is where enrolment ends and where a session used to stay forever.
//
// Every claimable session, not one: the lane opens a session per sweepable
// ASSET, so a tick over this fixture produces a native and a token session and
// claiming once would plan whichever the planner happened to pick.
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

// sweepSessionItems lists a session's items as deposit wallet -> status.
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

// TestEVMSweepSessionsRepeatSoLaterWalletsAreSwept is the proof that sweeping
// happens more than once.
//
// uq_evm_sweep_sessions_active_asset admits one session per project/asset while
// it is open, planning_cutoff_at freezes which wallets a session can ever see,
// and 'planned' had no successor — so the first tick of the lane enrolled the
// wallets that existed at that instant and every wallet created afterwards was
// invisible to sweeping forever, while the lane kept running and reporting
// success. Migration 61's completed_at is what ends a round.
func TestEVMSweepSessionsRepeatSoLaterWalletsAreSwept(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	networks := []uuid.UUID{fixture.BlockchainID}
	first := newSweepDepositWallet(t, db, fixture)
	firstSession := newQueuedSweepSession(t, db, fixture)
	store, err := evmsweep.NewStore(db, sweepPolicySet(t, fixture))
	if err != nil {
		t.Fatal(err)
	}
	planSweepSession(t, store, fixture, "repeat-planner-a")
	if items := sweepSessionItems(t, db, firstSession.ID); len(items) != 1 ||
		items[first.ID] != models.EVMSweepItemStatusQueued {
		t.Fatalf("first session items = %v, want the first wallet queued", items)
	}

	// While that session still has work its asset is taken. This is what the
	// completion must not break: two live sessions would plan one address twice.
	// uq_evm_sweep_sessions_active_asset makes the insert a no-op, which
	// QueueSession reports as a conflict.
	if _, err := store.QueueSession(
		context.Background(), evmsweep.QueueSessionRequest{
			ProjectID: outboundDefaultProjectID, BlockchainID: fixture.BlockchainID,
			ChainAssetID: fixture.NativeAssetID, RequestToken: uuid.New(),
			CreatedBy: "repeat-test",
		}); !errors.Is(err, evmsweep.ErrSessionConflict) {
		t.Fatalf("a second session over a working one returned %v, want a conflict", err)
	}
	if sessions := sweepSessionsForAsset(t, db, fixture); sessions != 1 {
		t.Fatalf("sessions for the asset = %d, want 1", sessions)
	}
	// The lane's own tick agrees, and this is the half that is easy to get
	// silently wrong: its candidate selector, not the unique index, is what
	// decides whether a second round is ever PROPOSED.
	if err := store.QueueDueEVMSessions(
		context.Background(), "repeat-lane", networks); err != nil {
		t.Fatalf("the session tick failed over an open round: %v", err)
	}
	if sessions := sweepSessionsForAsset(t, db, fixture); sessions != 1 {
		t.Fatalf("the tick opened a second session over a working one (%d total)",
			sessions)
	}

	// Nor may it be completed: closing the window on a queued item strands that
	// wallet's balance, because an item is only reservable while its session is
	// planned. Both the writer and the database refuse.
	if completed, err := store.CompleteFinishedSessions(
		context.Background(), networks); err != nil || completed != 0 {
		t.Fatalf("completed %d sessions with a queued item (err=%v), want 0",
			completed, err)
	}
	requireSweepDatabaseRefusal(t,
		completeSweepSessionRow(db, firstSession.ID),
		"23514", "queued items may not be completed")

	// The item leaves the lane the way a plan below the sweep threshold takes it.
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
	// Completing is idempotent, and a closed round can never be reopened: a
	// newer session for the same asset may already exist.
	if again, err := store.CompleteFinishedSessions(
		context.Background(), networks); err != nil || again != 0 {
		t.Fatalf("re-completed %d sessions (err=%v), want 0", again, err)
	}
	requireSweepDatabaseRefusal(t, db.Exec(`
		UPDATE evm_sweep_sessions SET completed_at = NULL, updated_at = clock_timestamp()
		 WHERE id = ?
	`, firstSession.ID).Error,
		"55000", "completed EVM sweep sessions are immutable")

	// A wallet that did not exist when the first session was created. Its
	// planning cutoff is frozen, so this wallet is invisible to it forever.
	second := newSweepDepositWallet(t, db, fixture)

	// Opened by the lane's own tick, not by a fixture: the selector that has to
	// notice the finished round is the one the worker runs.
	if err := store.QueueDueEVMSessions(
		context.Background(), "repeat-lane", networks); err != nil {
		t.Fatalf("the session tick failed after a round finished: %v", err)
	}
	var secondSession models.EVMSweepSession
	if err := db.Where(
		"project_id = ? AND blockchain_id = ? AND chain_asset_id = ? AND id <> ?",
		outboundDefaultProjectID, fixture.BlockchainID, fixture.NativeAssetID,
		firstSession.ID,
	).Take(&secondSession).Error; err != nil {
		t.Fatalf("the lane opened no second session for a finished asset: %v", err)
	}
	planSweepSession(t, store, fixture, "repeat-planner-b")

	// Enrolled in the ROUND, not in one named session. uq_evm_sweep_items_active
	// _lane is keyed on (blockchain, address) with no asset in it, so whichever
	// of the round's sessions plans an address first takes its lane and the
	// others skip it as address_lane_busy. What sweeping needs is that the
	// wallet is queued somewhere in the round.
	queued := sweepQueuedWalletsSince(t, db, firstSession.ID)
	if !queued[second.ID] {
		t.Fatalf("the wallet created after the first session is not queued in the "+
			"second round (queued = %v)", queued)
	}
	// The first wallet is enrolled again too: its earlier item left the address
	// lane, so a deposit that arrived since is swept on this round.
	if !queued[first.ID] {
		t.Fatalf("the first wallet is not queued in the second round (queued = %v)",
			queued)
	}
	if items := sweepSessionItems(t, db, secondSession.ID); len(items) != 2 {
		t.Fatalf("the second native session enrolled %d wallets, want both "+
			"considered (items = %v)", len(items), items)
	}
}

// sweepQueuedWalletsSince lists the deposit wallets a later round left queued,
// i.e. the ones the reservation stage will pick up.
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

// TestEVMSweepSessionCompletionRefusesLiveMoney is the other half of the
// completion rule, and the one that costs money if it is wrong.
//
// A session whose item holds an ACTIVE fee reservation has a signed or broadcast
// leg in flight. Completing it frees the asset for a second session that would
// plan the same address while the first transaction is still landing.
func TestEVMSweepSessionCompletionRefusesLiveMoney(t *testing.T) {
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
