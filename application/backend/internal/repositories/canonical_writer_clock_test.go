package repositories_test

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
)

// TestCanonicalWriterStampsObservationTimesFromTheDatabaseClock pins the
// clock discipline for first_observed_at/last_observed_at and detected_at. The
// sibling columns default to the database clock, and a Go-stamped time
// compared to it is the two-clock bug. The writer's own clock is skewed by an
// hour so an app-stamped value cannot pass by coincidence on a host whose
// clocks agree.
func TestCanonicalWriterStampsObservationTimesFromTheDatabaseClock(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	network := newCanonicalWriterNetwork(t, db, "writer-db-clock")
	skewed := func() time.Time { return time.Now().UTC().Add(-time.Hour) }
	writer, err := canonical.NewWriter(db, canonical.WithClock(skewed))
	if err != nil {
		t.Fatal(err)
	}

	from := "0x" + strings.Repeat("31", 20)
	to := "0x" + strings.Repeat("32", 20)
	batch := network.transferBatch(t, "73", 3, from, to, "1000000000000000000")
	batch.ObservedAt = time.Time{} // unset: the writer must stamp it
	if _, err := writer.Write(context.Background(), batch); err != nil {
		t.Fatalf("write: %v", err)
	}

	secondsFromDatabaseClock := func(query string) float64 {
		t.Helper()
		var rows []struct {
			Seconds float64 `gorm:"column:seconds"`
		}
		if err := db.Raw(query, network.blockchainID).Scan(&rows).Error; err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 {
			t.Fatalf("expected exactly one row, got %d", len(rows))
		}
		return rows[0].Seconds
	}

	observed := secondsFromDatabaseClock(`
		SELECT extract(epoch FROM (clock_timestamp() - first_observed_at)) AS seconds
		  FROM chain_event_observations WHERE blockchain_id = ?`)
	if math.Abs(observed) > 30 {
		t.Fatalf("first_observed_at is %.0fs from the database clock: stamped by the app clock", observed)
	}

	conflict := &canonical.ContentConflictError{
		BlockchainID:         network.blockchainID,
		EventKey:             batch.Transactions[0].Events[0].EventKey,
		IncumbentSource:      models.ChainEventSourceNode,
		ObservedSource:       models.ChainEventSourceIndexer,
		IncumbentContentHash: [32]byte{1},
		ObservedContentHash:  [32]byte{2},
		Reason:               "clock test",
		Provider:             "geth:test",
		ObservationKey:       "clock",
	}
	if err := writer.PersistConflict(context.Background(), conflict); err != nil {
		t.Fatalf("persist conflict: %v", err)
	}
	detected := secondsFromDatabaseClock(`
		SELECT extract(epoch FROM (clock_timestamp() - detected_at)) AS seconds
		  FROM chain_ingest_conflicts WHERE blockchain_id = ?`)
	if math.Abs(detected) > 30 {
		t.Fatalf("detected_at is %.0fs from the database clock: stamped by the app clock", detected)
	}
}
