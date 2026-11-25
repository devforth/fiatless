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

// A misspelled column is not a compile error: run the raw SQL against the live schema with an unknown id.
func TestTronWorkerQueriesParseAgainstTheLiveSchema(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	// networkIDs too: with an empty list the session-closing query silently does nothing.
	network := uuid.New()
	worker := &TronSweepWorker{}
	worker.store = &Store{db: db}
	worker.blockchainID = network
	worker.networkIDs = []uuid.UUID{network}
	// The shared chainSweepWorker methods reach Namespace/Standards through lane.
	worker.lane = worker

	candidate, found, err := worker.nextReservableItem(t.Context(), nil)
	if err != nil {
		t.Fatalf("the reservable-item query does not run: %v", err)
	}
	if found || candidate.ItemID != uuid.Nil {
		t.Fatalf("an empty schema produced item %s", candidate.ItemID)
	}

	if err := worker.QueueSessions(t.Context()); err != nil {
		t.Fatalf("the session-candidate query does not run: %v", err)
	}
}

func TestTronExpiredUnsentCandidateQueryParses(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)

	err := db.Transaction(func(tx *gorm.DB) error {
		_, err := claimExpiredUnsentCandidate(tx, []uuid.UUID{uuid.New()})
		return err
	})
	if err == nil {
		t.Fatal("an empty schema produced an expired-unsent candidate")
	}
	if !strings.Contains(err.Error(), ErrNoExpiredUnsentExecution.Error()) {
		t.Fatalf("the expired-unsent query failed for a schema reason: %v", err)
	}
}

// A broken replay loader makes a signed retry look like fresh work, and the lane would sign again.
func TestTronPersistedAttemptQueryParses(t *testing.T) {
	t.Parallel()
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
