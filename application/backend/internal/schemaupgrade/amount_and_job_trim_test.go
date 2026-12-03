package schemaupgrade

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"fiatless/internal/testutil"
)

const amountAndJobTrim = "_an_amount_is_its_numeric_and_unwritten_job_columns_leave."

// The trim's rollback on a populated install: every column it restores is filled from what stayed, and the upgrade
// runs again on that data.
func TestTheAmountAndJobTrimRollsBackAPopulatedInstall(t *testing.T) {
	f := seedLiveFixture(t)
	payout := f.signingWithdrawal(t, "trim-rollback-test")
	f.reserve(t, f.db, payout, "trim-rollback-test")
	registered, other := uuid.New(), uuid.New()
	mustExec(t, f.db, `INSERT INTO webhook_endpoints (id, url) VALUES (?, 'https://merchant.example.com/a'),
		(?, 'https://merchant.example.com/b')`, registered, other)
	mustExec(t, f.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
		VALUES (gen_random_uuid(), 'admin_user', 'operator:key-1', 'webhook_endpoint.register', 'webhook_endpoint', ?,
		        clock_timestamp())`, registered.String())
	mustExec(t, f.db, `
		INSERT INTO webhook_deliveries (id, outbox_event_id, webhook_endpoint_id, status, attempt_count, next_attempt_at,
		                                replay_generation, created_at, updated_at)
		SELECT gen_random_uuid(), event.id, endpoint.id, 'pending', 0, clock_timestamp(), 0, clock_timestamp(),
		       clock_timestamp()
		  FROM outbox_events AS event CROSS JOIN webhook_endpoints AS endpoint
		 WHERE event.aggregate_id = ?`, payout.String())
	mustExec(t, f.db, `
		UPDATE webhook_deliveries AS delivery
		   SET status = 'delivering', attempt_count = 1, lease_fencing_token = 1, last_attempt_at = at.now,
		       lease_expires_at = at.now + interval '1 minute', next_attempt_at = NULL, updated_at = at.now
		  FROM (SELECT clock_timestamp() AS now) AS at`)
	mustExec(t, f.db, `
		UPDATE webhook_deliveries
		   SET status = 'delivered', last_status_code = 200, terminal_at = clock_timestamp(), lease_expires_at = NULL,
		       updated_at = clock_timestamp()
		 WHERE webhook_endpoint_id = ?`, registered)
	mustExec(t, f.db, `
		INSERT INTO idempotency_keys (id, idempotency_key, operation, request_hash, resource_id, response_status,
		                              response_headers, response_body, expires_at)
		VALUES (gen_random_uuid(), 'trim-done', 'POST /api/v1/withdrawals', sha256('done'::bytea), ?, 202, '{}', '{}',
		        clock_timestamp() + interval '1 day'),
		       (gen_random_uuid(), 'trim-open', 'POST /api/v1/wallets', sha256('open'::bytea), NULL, NULL, NULL, NULL,
		        clock_timestamp() + interval '1 day')`, payout)

	down, _ := migrationFileBySlug(t, amountAndJobTrim, "down")
	up, _ := migrationFileBySlug(t, amountAndJobTrim, "up")
	err := f.db.Transaction(func(tx *gorm.DB) error {
		mustExec(t, tx, evidenceGuard.ReplaceAllString(migrationBody(t, down), ""))
		var restored struct {
			Payouts, Holds, Postings, Events             bool
			Done, Open, Delivering, Delivered, Endpoints int64
		}
		if err := tx.Raw(`
			SELECT (SELECT count(*) > 0 AND bool_and(raw_amount = amount::text) FROM withdrawals) AS payouts,
			       (SELECT count(*) > 0 AND bool_and(raw_amount = amount::text) FROM withdrawal_reservations) AS holds,
			       (SELECT count(*) > 0 AND bool_and(raw_amount = amount::text) FROM project_asset_postings) AS postings,
			       (SELECT count(*) > 0 AND bool_and(schema_version = 1 AND available_at = occurred_at AND attempt_count = 0)
			          FROM outbox_events) AS events,
			       (SELECT count(*) FROM idempotency_keys WHERE idempotency_key = 'trim-done' AND status = 'completed'
			           AND resource_type = 'withdrawal' AND completed_at = created_at
			           AND request_hash_algorithm = 'sha256') AS done,
			       (SELECT count(*) FROM idempotency_keys WHERE idempotency_key = 'trim-open' AND status = 'processing'
			           AND resource_type IS NULL AND completed_at IS NULL) AS open,
			       (SELECT count(*) FROM webhook_deliveries WHERE status = 'delivering' AND lease_owner = 'rollback'
			           AND lease_acquired_at = last_attempt_at AND delivered_at IS NULL) AS delivering,
			       (SELECT count(*) FROM webhook_deliveries WHERE status = 'delivered' AND delivered_at = terminal_at
			           AND lease_owner IS NULL) AS delivered,
			       (SELECT count(*) FROM webhook_endpoints
			         WHERE (id = @registered AND created_by = 'key-1') OR (id = @other AND created_by = 'unknown'))
			           AS endpoints`,
			map[string]any{"registered": registered, "other": other}).Scan(&restored).Error; err != nil {
			return err
		}
		if !restored.Payouts || !restored.Holds || !restored.Postings || !restored.Events || restored.Done != 1 || restored.Open != 1 || restored.Delivering != 1 || restored.Delivered != 1 ||
			restored.Endpoints != 2 {
			t.Errorf("the rollback restored %+v, want every row filled from what stayed", restored)
		}
		mustExec(t, tx, migrationBody(t, up))
		return errRolledBack
	})
	if !errors.Is(err, errRolledBack) {
		t.Fatalf("the rollback and upgrade again: %v", err)
	}
}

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
