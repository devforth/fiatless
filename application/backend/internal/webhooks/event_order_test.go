package webhooks_test

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/testutil"
)

// A tie reads a microsecond after the aggregate's event written before it; other aggregates keep their time.
func TestAnAggregatesEventsWrittenAtOneTimeReadInWriteOrder(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	payout, other := uuid.NewString(), uuid.NewString()
	var at time.Time
	const columns = `INSERT INTO outbox_events (id, deduplication_key, event_type, aggregate_type, aggregate_id,
		payload, occurred_at, available_at, created_at) VALUES `
	write := func(tx *gorm.DB, key, aggregateType, aggregateID, status string) error {
		return tx.Exec(columns+`(gen_random_uuid(), ?, ?, ?, ?, jsonb_build_object('status', ?::text), ?, ?,
			clock_timestamp())`, "test:"+key, "withdrawal."+status, aggregateType, aggregateID, status, at, at).Error
	}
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
				if err := write(tx, fmt.Sprint(index), event.aggregateType, event.aggregateID, event.status); err != nil {
					return err
				}
			}
			// One statement: its second row sees its first.
			return tx.Exec(columns+`
				(gen_random_uuid(), 'test:5', 'withdrawal.signing', 'withdrawal', ?, '{"status": "signing"}', ?, ?,
				 clock_timestamp()),
				(gen_random_uuid(), 'test:6', 'withdrawal.broadcast', 'withdrawal', ?, '{"status": "broadcast"}', ?, ?,
				 clock_timestamp())`, other, at, at, other, at, at).Error
		}); err != nil {
			t.Fatalf("write one transaction's events: %v", err)
		}
		if err := write(runtime, "later", "withdrawal", payout, "failed"); err != nil {
			t.Fatalf("write a later event at the same time: %v", err)
		}
	})

	var got string
	if err := db.Raw(`
		SELECT string_agg(aggregate_type || ':' || CASE aggregate_id WHEN ? THEN 'payout' ELSE 'other' END || ' ' ||
		                  event_type || ' +' || (extract(epoch FROM occurred_at - ?::timestamptz) * 1000000)::bigint,
		                  ', ' ORDER BY created_at, deduplication_key)
		  FROM outbox_events`, payout, at).Scan(&got).Error; err != nil {
		t.Fatalf("read the events: %v", err)
	}
	if want := "withdrawal:payout withdrawal.broadcast +0, withdrawal:payout withdrawal.confirming +1, " +
		"withdrawal:other withdrawal.queued +0, chain_transaction:payout withdrawal.confirmed +0, " +
		"withdrawal:payout withdrawal.confirmed +2, withdrawal:other withdrawal.signing +1, " +
		"withdrawal:other withdrawal.broadcast +2, withdrawal:payout withdrawal.failed +3"; got != want {
		t.Fatalf("events, microseconds after the transaction's time:\n got %s\nwant %s", got, want)
	}
	for aggregate, want := range map[string]string{payout: "withdrawal.failed/failed", other: "withdrawal.broadcast/broadcast"} {
		if got := testutil.MerchantEndStates(t, db, "withdrawal", aggregate); !slices.Equal(got, []string{want}) {
			t.Fatalf("a merchant applying the docs' rule ends at %v, want only %s", got, want)
		}
	}
}
