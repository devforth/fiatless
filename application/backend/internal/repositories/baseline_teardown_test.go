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

// baselineTeardownBody is the whole rollback: every down migration at or above the
// baseline head, newest first, with each file's BEGIN/COMMIT stripped so the caller
// can run it in one transaction and observe the refusal.
//
// It names version 8 because 8 is the frozen head of the v1 baseline. Repairs land
// at 9 and above, and this picks those up too — which is right, since a real
// rollback runs newest-first and has to pass through them before reaching 8.
func baselineTeardownBody(t *testing.T) string {
	t.Helper()
	return testutil.ConcatenatedDownMigrationsFrom(t, 8)
}

// TestTheBaselineTeardownRefusesToDestroyMoneyEvidence replaces ten near-identical
// per-migration down-guard tests.
//
// The audited stream carried 64 separate "cannot downgrade migration N while X
// evidence exists" refusals, and a test for most of them. Squashing rewrote every
// down as a generated drop and all 64 disappeared. One guard replaces them, and it
// lives on the HEAD migration's down: golang-migrate runs downs in strictly
// descending order, so the head's down is the first statement of any rollback and
// nothing below it is reachable without passing it. It was written onto version 8
// when 8 was the head, and because an applied migration cannot be edited, every
// repair since has had to carry its own copy forward -- 9 and 10 both do. The rule
// is emptiness rather than a per-feature flag, which is strictly wider than the 64
// it replaces.
//
// This is the money half of that guard's proof. The other half — that an EMPTY
// database still tears down, so the guard is not simply refusing everything — is
// scripts/migrations/prove-evidence-guard.sh, which drives the real migrate CLI
// through all four outcomes. Both halves are needed: without the script this test
// passes against a guard that blocks unconditionally.
func TestTheBaselineTeardownRefusesToDestroyMoneyEvidence(t *testing.T) {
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

	// A refusal that still dropped something would be worse than no guard, because
	// the operator would read "refused" and believe nothing happened.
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

// TestTheBaselineTeardownDoesNotRaceALiveQueueWriter preserves the property
// TestEVMSweepPlanningFoundationDownSerializesWithQueueWriter asserted.
//
// A live queue writer holds chain policy in RowShare and reaches the execution
// tables through its insert trigger. A teardown that touched an execution table
// first would close that cycle and PostgreSQL would kill it with a deadlock (40P01)
// instead of letting it reach the guard that should refuse cleanly. So the first
// down of any rollback takes evm_sweep_sessions in ACCESS EXCLUSIVE before anything
// else, and before the evidence check — otherwise a writer could commit between the
// check and the DROPs, and the guard would have cleared a database that is no longer
// empty. Named relatively because the head moves: every down at or above the
// baseline head carries this lock, and whichever one runs first is the one that has
// to.
//
// The refusal must be a REFUSAL, not a deadlock. Both abort the transaction, so a
// test that only asserted "the teardown failed" would pass on the bug this guards.
func TestTheBaselineTeardownDoesNotRaceALiveQueueWriter(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	ensureSweepFixtureEnabled(t, db, fixture)
	policies := sweepPolicySet(t, fixture)

	// Hold the policy row so the queue writer parks mid-transaction, having already
	// taken its sweep-table locks. That is the window the teardown must not race.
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
				ProjectID: outboundDefaultProjectID, BlockchainID: fixture.BlockchainID,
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
