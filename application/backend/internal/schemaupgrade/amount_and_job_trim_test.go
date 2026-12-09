package schemaupgrade

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A delivery's lease is its fence and an expiry after the claim's own attempt; a delivered one has ended.
func TestADeliveryKeepsItsLeaseAndResultFences(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	endpoint := uuid.New()
	mustExec(t, db, `INSERT INTO webhook_endpoints (id, url) VALUES (?, 'https://merchant.example.com/fences')`, endpoint)
	newDelivery := func() uuid.UUID {
		id, event := uuid.New(), uuid.New()
		mustExec(t, db, `
			INSERT INTO outbox_events (id, deduplication_key, event_type, aggregate_type, aggregate_id, payload, occurred_at)
			VALUES (?, ?, 'payout.queued', 'withdrawal', ?, '{}', clock_timestamp())`, event, "test:"+event.String(),
			id.String())
		mustExec(t, db, `
			INSERT INTO webhook_deliveries (id, outbox_event_id, webhook_endpoint_id, status, attempt_count,
			                                next_attempt_at, replay_generation, created_at, updated_at)
			VALUES (?, ?, ?, 'pending', 0, clock_timestamp(), 0, clock_timestamp(), clock_timestamp())`,
			id, event, endpoint)
		return id
	}
	// The claim as the lane writes it, its lease expiring lease after the attempt it stamps.
	claim := func(id uuid.UUID, lease string) error {
		return db.Exec(`
			UPDATE webhook_deliveries AS delivery
			   SET status = 'delivering', attempt_count = delivery.attempt_count + 1,
			       lease_fencing_token = delivery.lease_fencing_token + 1, last_attempt_at = at.now,
			       lease_expires_at = at.now + ?::interval, next_attempt_at = NULL, updated_at = at.now
			  FROM (SELECT clock_timestamp() AS now) AS at
			 WHERE delivery.id = ?`, lease, id).Error
	}
	end := func(id uuid.UUID, terminal string) error {
		return db.Exec(`
			UPDATE webhook_deliveries
			   SET status = 'delivered', last_status_code = 200, terminal_at = `+terminal+`, lease_expires_at = NULL,
			       updated_at = clock_timestamp()
			 WHERE id = ?`, id).Error
	}
	refusedBy := func(err error, constraint string) bool {
		var refusal *pgconn.PgError
		return errors.As(err, &refusal) && refusal.Code == "23514" && refusal.ConstraintName == constraint
	}

	held := newDelivery()
	if err := claim(held, "1 minute"); err != nil {
		t.Fatalf("a claim whose lease expires after its attempt: %v", err)
	}
	if err := claim(newDelivery(), "0 seconds"); !refusedBy(err, "ck_webhook_deliveries_lease") {
		t.Fatalf("a claim whose lease expires at its attempt = %v, want ck_webhook_deliveries_lease", err)
	}
	if err := end(held, "NULL"); !refusedBy(err, "ck_webhook_deliveries_result") {
		t.Fatalf("a delivered delivery without terminal_at = %v, want ck_webhook_deliveries_result", err)
	}
	if err := end(held, "clock_timestamp()"); err != nil {
		t.Fatalf("a delivered delivery that ended: %v", err)
	}
}
