package repositories_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// 8 is the v1 baseline head; later downs are included, as a real rollback runs through them first.
func baselineTeardownBody(t *testing.T) string {
	t.Helper()
	return testutil.ConcatenatedDownMigrationsFrom(t, 8)
}

// Proves only the refusal: it would also pass against a guard that refuses an empty database.
func TestTheBaselineTeardownRefusesToDestroyMoneyEvidence(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	ensureSweepFixtureEnabled(t, db, fixture)
	session := newQueuedSweepSession(t, db, fixture)

	err := db.Transaction(func(tx *gorm.DB) error {
		return tx.Exec(baselineTeardownBody(t)).Error
	})
	if err == nil {
		t.Fatal("the teardown destroyed a database holding a queued sweep session")
	}
	if postgresCode(err) != "55000" ||
		!strings.Contains(err.Error(), "refusing to roll back the v1 baseline") {
		t.Fatalf("teardown error = %v, want the 55000 evidence refusal", err)
	}

	for _, relation := range evmSweepPlanningRelations {
		if !evmSweepRelationExists(t, db, relation) {
			t.Fatalf("the refused teardown removed %s", relation)
		}
	}
	var surviving int64
	if err := db.Raw(
		"SELECT count(*) FROM evm_sweep_sessions WHERE id = ?", session.ID,
	).Scan(&surviving).Error; err != nil {
		t.Fatal(err)
	}
	if surviving != 1 {
		t.Fatalf("queued sweep session rows after the refusal = %d, want 1", surviving)
	}
}

// Must refuse, not deadlock (40P01): both abort, so asserting only failure would pass on the bug.
func TestTheBaselineTeardownDoesNotRaceALiveQueueWriter(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	ensureSweepFixtureEnabled(t, db, fixture)
	policies := sweepPolicySet(t, fixture)

	// Parks the queue writer mid-transaction, after it has taken its sweep-table locks.
	blocker := db.Begin()
	if blocker.Error != nil {
		t.Fatal(blocker.Error)
	}
	defer blocker.Rollback()
	var locked string
	if err := blocker.Raw(`
		SELECT chain_asset_id FROM chain_asset_states
		 WHERE chain_asset_id = ? FOR UPDATE
	`, fixture.NativeAssetID).Scan(&locked).Error; err != nil ||
		locked != fixture.NativeAssetID.String() {
		t.Fatalf("lock sweep policy row: id=%s err=%v", locked, err)
	}

	queuePID := make(chan int, 1)
	queueDone := make(chan error, 1)
	go func() {
		queueDone <- db.Connection(func(conn *gorm.DB) error {
			var pid int
			if err := conn.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
				return err
			}
			queuePID <- pid
			store, err := evmsweep.NewStore(conn, policies)
			if err != nil {
				return err
			}
			_, err = store.QueueSession(context.Background(), evmsweep.QueueSessionRequest{
				BlockchainID: fixture.BlockchainID,
				ChainAssetID: fixture.NativeAssetID, RequestToken: uuid.New(),
				CreatedBy: "baseline-teardown-race",
			})
			return err
		})
	}()
	queueBackend := <-queuePID
	waitForPostgresRelationLock(t, db, queueBackend, "evm_sweep_sessions", "RowExclusiveLock")
	waitForPostgresLockWait(t, db, queueBackend)

	downPID := make(chan int, 1)
	downDone := make(chan error, 1)
	go func() {
		downDone <- db.Connection(func(conn *gorm.DB) error {
			var pid int
			if err := conn.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
				return err
			}
			downPID <- pid
			return conn.Transaction(func(tx *gorm.DB) error {
				return tx.Exec(baselineTeardownBody(t)).Error
			})
		})
	}()
	downBackend := <-downPID
	waitForPostgresLockWait(t, db, downBackend)

	if err := blocker.Commit().Error; err != nil {
		t.Fatalf("release sweep policy row: %v", err)
	}
	select {
	case err := <-queueDone:
		if err != nil {
			t.Fatalf("queue writer after lock release: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("queue writer did not complete")
	}
	select {
	case err := <-downDone:
		if err == nil {
			t.Fatal("the concurrent teardown succeeded against a live queue writer")
		}
		if postgresCode(err) == "40P01" {
			t.Fatalf("the teardown DEADLOCKED against the queue writer instead of "+
				"refusing: %v\nThe first down of the rollback must take "+
				"public.evm_sweep_sessions in "+
				"ACCESS EXCLUSIVE before it touches any other sweep table.", err)
		}
		if postgresCode(err) != "55000" ||
			!strings.Contains(err.Error(), "refusing to roll back the v1 baseline") {
			t.Fatalf("concurrent teardown error = %v, want the 55000 evidence refusal", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("concurrent teardown did not complete")
	}
	for _, relation := range evmSweepPlanningRelations {
		if !evmSweepRelationExists(t, db, relation) {
			t.Fatalf("the refused concurrent teardown removed %s", relation)
		}
	}
}
