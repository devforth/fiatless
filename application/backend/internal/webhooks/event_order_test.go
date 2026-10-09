package webhooks_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/testutil"
)

const outboxColumns = `INSERT INTO outbox_events (id, deduplication_key, event_type, aggregate_type, aggregate_id,
	payload, occurred_at, available_at, created_at) VALUES `

func writeOutboxEvent(tx *gorm.DB, key, aggregateType, aggregateID, status string, at any) error {
	return tx.Exec(outboxColumns+`(gen_random_uuid(), ?, ?, ?, ?, jsonb_build_object('status', ?::text), ?, ?,
		clock_timestamp())`, "test:"+key, "withdrawal."+status, aggregateType, aggregateID, status, at, at).Error
}

// Each event, in write order, as microseconds after at.
func outboxEventsAfter(t *testing.T, db *gorm.DB, payout string, at time.Time) string {
	t.Helper()
	var got string
	if err := db.Raw(`
		SELECT string_agg(aggregate_type || ':' || CASE aggregate_id WHEN ? THEN 'payout' ELSE 'other' END || ' ' ||
		                  event_type || ' ' || CASE WHEN shift.us >= 0 THEN '+' ELSE '' END || shift.us,
		                  ', ' ORDER BY created_at, deduplication_key)
		  FROM outbox_events,
		       LATERAL (SELECT (extract(epoch FROM occurred_at - ?::timestamptz) * 1000000)::bigint AS us) AS shift`,
		payout, at).Scan(&got).Error; err != nil {
		t.Fatalf("read the events: %v", err)
	}
	return got
}

// A tie reads a millisecond after the aggregate's event written before it; other aggregates keep their time.
func TestAnAggregatesEventsWrittenAtOneTimeReadInWriteOrder(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	payout, other := uuid.NewString(), uuid.NewString()
	var at time.Time
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := runtime.Transaction(func(tx *gorm.DB) error {
			if err := tx.Raw(`SELECT clock_timestamp()`).Scan(&at).Error; err != nil {
				return err
			}
			for index, event := range []struct{ aggregateType, aggregateID, status string }{
				{"withdrawal", payout, "broadcast"},
				{"withdrawal", payout, "confirming"},
				{"withdrawal", other, "queued"},
				{"chain_transaction", payout, "confirmed"},
				{"withdrawal", payout, "confirmed"},
			} {
				if err := writeOutboxEvent(tx, fmt.Sprint(index), event.aggregateType, event.aggregateID,
					event.status, at); err != nil {
					return err
				}
			}
			// One statement: its second row sees its first.
			return tx.Exec(outboxColumns+`
				(gen_random_uuid(), 'test:5', 'withdrawal.signing', 'withdrawal', ?, '{"status": "signing"}', ?, ?,
				 clock_timestamp()),
				(gen_random_uuid(), 'test:6', 'withdrawal.broadcast', 'withdrawal', ?, '{"status": "broadcast"}', ?, ?,
				 clock_timestamp())`, other, at, at, other, at, at).Error
		}); err != nil {
			t.Fatalf("write one transaction's events: %v", err)
		}
		if err := writeOutboxEvent(runtime, "later", "withdrawal", payout, "failed", at); err != nil {
			t.Fatalf("write a later event at the same time: %v", err)
		}
	})

	if got, want := outboxEventsAfter(t, db, payout, at),
		"withdrawal:payout withdrawal.broadcast +0, withdrawal:payout withdrawal.confirming +1000, "+
			"withdrawal:other withdrawal.queued +0, chain_transaction:payout withdrawal.confirmed +0, "+
			"withdrawal:payout withdrawal.confirmed +2000, withdrawal:other withdrawal.signing +1000, "+
			"withdrawal:other withdrawal.broadcast +2000, withdrawal:payout withdrawal.failed +3000"; got != want {
		t.Fatalf("events, microseconds after the transaction's time:\n got %s\nwant %s", got, want)
	}
	for aggregate, want := range map[string]string{payout: "withdrawal.failed/failed", other: "withdrawal.broadcast/broadcast"} {
		if got := testutil.MerchantEndStates(t, db, "withdrawal", aggregate); !slices.Equal(got, []string{want}) {
			t.Fatalf("a merchant applying the docs' rule ends at %v, want only %s", got, want)
		}
	}
}

// Write order wins over a writer's own clock: an earlier or nearer time moves to a millisecond past the latest event.
func TestALaterWrittenEventReadsAMillisecondPastItsAggregatesLatest(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	payout, other := uuid.NewString(), uuid.NewString()
	at := time.Date(2026, 10, 9, 11, 18, 16, 809308000, time.UTC)
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		for _, event := range []struct {
			key, aggregateID, status string
			at                       time.Time
		}{
			{"0", payout, "queued", at},
			{"1", payout, "signing", at.Add(-time.Hour)},                // an earlier clock
			{"2", other, "queued", at.Add(-time.Hour)},                  // another payout keeps its own
			{"3", payout, "broadcast", at.Add(1500 * time.Microsecond)}, // half a millisecond past the latest
			{"4", payout, "confirming", at.Add(7 * time.Millisecond)},   // far enough already
			{"5", payout, "confirmed", at.Add(8 * time.Millisecond)},    // exactly a millisecond past
		} {
			if err := writeOutboxEvent(runtime, event.key, "withdrawal", event.aggregateID, event.status,
				event.at); err != nil {
				t.Fatalf("write %s: %v", event.status, err)
			}
		}
		// A missing time is still refused, not filled in.
		err := writeOutboxEvent(runtime, "6", "withdrawal", payout, "failed", nil)
		if err == nil || !strings.Contains(err.Error(), `null value in column "occurred_at"`) {
			t.Fatalf("an event with no time was written or refused for another reason: %v", err)
		}
	})

	if got, want := outboxEventsAfter(t, db, payout, at),
		"withdrawal:payout withdrawal.queued +0, withdrawal:payout withdrawal.signing +1000, "+
			"withdrawal:other withdrawal.queued -3600000000, withdrawal:payout withdrawal.broadcast +2000, "+
			"withdrawal:payout withdrawal.confirming +7000, withdrawal:payout withdrawal.confirmed +8000"; got != want {
		t.Fatalf("events, microseconds after the first:\n got %s\nwant %s", got, want)
	}
	if got := testutil.MerchantEndStates(t, db, "withdrawal", payout); !slices.Equal(got,
		[]string{"withdrawal.confirmed/confirmed"}) {
		t.Fatalf("a merchant applying the docs' rule ends at %v, want only withdrawal.confirmed/confirmed", got)
	}
}
