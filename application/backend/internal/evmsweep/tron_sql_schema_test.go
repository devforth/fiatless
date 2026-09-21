package evmsweep

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// TestMain starts the shared Postgres this package's SQL tests need.
//
// Every other test here is a pure unit test and stays that way. These two are
// not, and cannot be: they exist to prove that raw SQL written in Go actually
// parses against the real schema, which is a question only a database answers.
func TestMain(m *testing.M) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		fmt.Fprintln(os.Stderr, "failed to start shared postgres:", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

// TestTronWorkerQueriesParseAgainstTheLiveSchema is the cheapest possible guard
// against the mistake that has cost the most time on this lane.
//
// A misspelled column in a raw query is not a compile error. It surfaces as
// PostgreSQL 42703 at runtime, on a path that may only run once a real deposit
// arrives -- and in a negative test it can even look like a PASS, because the
// statement was refused just not for the reason the test named.
//
// These two queries have no unit-testable surface: one selects work, the other
// finds the candidates to sweep, and both are pure SQL. Running them against a live
// schema with a nonexistent blockchain id proves every identifier resolves,
// while returning no rows and writing nothing.
func TestTronWorkerQueriesParseAgainstTheLiveSchema(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	// networkIDs, not just blockchainID: the constructor always sets both, and
	// QueueSessions now closes finished sessions first — which is a third raw
	// query, and one that silently does nothing when handed an empty network
	// list.
	network := uuid.New()
	worker := &TronSweepWorker{}
	worker.store = &Store{db: db}
	worker.blockchainID = network
	worker.networkIDs = []uuid.UUID{network}
	// lane resolves to worker itself: chainSweepWorker's shared methods reach
	// Namespace/Standards through it, and this test's only job is to prove the
	// raw SQL parses, not to exercise a second worker's wiring.
	worker.lane = worker

	candidate, found, err := worker.nextReservableItem(t.Context())
	if err != nil {
		t.Fatalf("the reservable-item query does not run: %v", err)
	}
	if found || candidate.ItemID != uuid.Nil {
		t.Fatalf("an empty schema produced item %s", candidate.ItemID)
	}

	// QueueSessions runs its candidate query and then queues nothing, because
	// the query returns nothing. That exercises the SQL without needing a
	// project, a checkpoint or an allowlist revision to exist.
	if err := worker.QueueSessions(t.Context()); err != nil {
		t.Fatalf("the session-candidate query does not run: %v", err)
	}
}

// TestTronExpiredUnsentCandidateQueryParses covers the third raw query, the one
// whose failure would be silent in the worst way.
//
// claimExpiredUnsentCandidate is what finds a sweep whose signed bytes provably
// expired. If it could not run, the expiry task would error every tick -- but if
// it ran and matched nothing because of a wrong join, it would return "no work"
// forever and every wedged fee hold would stay active, understating project
// balances with nothing in the logs.
func TestTronExpiredUnsentCandidateQueryParses(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	err := db.Transaction(func(tx *gorm.DB) error {
		_, err := claimExpiredUnsentCandidate(tx, []uuid.UUID{uuid.New()})
		return err
	})
	// The only acceptable outcome against an empty schema is "nothing eligible".
	// A SQL error would arrive as something else entirely.
	if err == nil {
		t.Fatal("an empty schema produced an expired-unsent candidate")
	}
	if !strings.Contains(err.Error(), ErrNoExpiredUnsentExecution.Error()) {
		t.Fatalf("the expired-unsent query failed for a schema reason: %v", err)
	}
}

// TestTronPersistedAttemptQueryParses covers the replay loader, which joins the
// Tron sidecar. A wrong column there would make every retry of a signed Tron
// sweep look like fresh work -- and signing again is the one thing this lane must
// never do.
func TestTronPersistedAttemptQueryParses(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	err := db.Transaction(func(tx *gorm.DB) error {
		lease := PreparationLease{
			ExecutionID:  uuid.New(),
			ItemID:       uuid.New(),
			BlockchainID: uuid.New(),
		}
		ids := deterministicExecutionIDs{}
		_, found, err := loadPersistedTronSweepAttempt(
			tx, lease, ids, "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t",
		)
		if err != nil {
			return err
		}
		if found {
			return fmt.Errorf("an empty schema produced a persisted attempt")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("the persisted-attempt query does not run: %v", err)
	}
}
