package repositories_test

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

// Two explicit transactions, not goroutines: a goroutine race measures connection setup and hides the bug.
func TestWebhookEndpointQuotaIsSerialized(t *testing.T) {
	t.Parallel()
	const quota = 50
	db := testutil.NewPostgresDB(t)
	store := repositoriestest.NewExternalStore(t, db)

	for index := 0; index < quota-1; index++ {
		if _, _, err := store.RegisterWebhookEndpoint(
			t.Context(), repositories.RegisterWebhookEndpointParams{
				URL:          fmt.Sprintf("https://quota.example.com/seed/%d", index),
				RegisteredBy: "quota-test",
			}); err != nil {
			t.Fatalf("seed endpoint %d: %v", index, err)
		}
	}

	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	first, err := sqlDB.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := sqlDB.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()

	holder, err := first.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback()
	if _, err := holder.ExecContext(t.Context(), insertWebhookEndpointSQL,
		uuid.New(), "https://quota.example.com/holder"); err != nil {
		t.Fatalf("first registration: %v", err)
	}

	// lock_timeout turns blocking into an observable error; without serialization this INSERT succeeds.
	blocked, err := second.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := blocked.ExecContext(t.Context(), "SET LOCAL lock_timeout = '2s'"); err != nil {
		t.Fatal(err)
	}
	_, err = blocked.ExecContext(t.Context(), insertWebhookEndpointSQL,
		uuid.New(), "https://quota.example.com/contender")
	_ = blocked.Rollback()
	var blockedErr *pgconn.PgError
	if !errors.As(err, &blockedErr) || blockedErr.Code != "55P03" {
		t.Fatalf("concurrent registration error = %v, want lock_not_available (55P03): "+
			"the second insert did not wait for the first", err)
	}

	if err := holder.Commit(); err != nil {
		t.Fatalf("commit first registration: %v", err)
	}
	if _, _, err := store.RegisterWebhookEndpoint(
		t.Context(), repositories.RegisterWebhookEndpointParams{
			URL:          "https://quota.example.com/contender",
			RegisteredBy: "quota-test",
		}); !isConflict(err, "webhook_endpoint_limit_reached") {
		t.Fatalf("over-quota registration error = %v, want webhook_endpoint_limit_reached", err)
	}

	var active int64
	if err := db.Raw(`
		SELECT count(*) FROM webhook_endpoints
		 WHERE status = 'active'
	`).Scan(&active).Error; err != nil {
		t.Fatal(err)
	}
	if active != quota {
		t.Fatalf("install holds %d active endpoints, want exactly the quota %d", active, quota)
	}
}

const insertWebhookEndpointSQL = `
	INSERT INTO webhook_endpoints (
		id, url, description, secret_version, status,
		created_at, updated_at
	) VALUES ($1, $2, NULL, 1, 'active', now(), now())`

func TestWebhookDeliveryInspectionAndIdempotentReplay(t *testing.T) {
	t.Parallel()
	status := http.StatusInternalServerError
	fixture := testutil.NewWebhookFixture(t, func() int { return status })
	store := repositoriestest.NewExternalStore(t, fixture.DB)
	fixture.EmitEvent(t, "payout.confirmed", `{"amount":"1"}`)

	if err := fixture.Worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("first attempt: %v", err)
	}
	if err := fixture.DB.Exec(`
		UPDATE webhook_deliveries
		   SET attempt_count = max_attempts - 1,
		       next_attempt_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE status = 'pending'
	`).Error; err != nil {
		t.Fatalf("advance attempts: %v", err)
	}
	if err := fixture.Worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("final attempt: %v", err)
	}

	deadLetters, err := store.ListWebhookDeliveries(
		t.Context(),
		repositories.WebhookDeliveryListQuery{Limit: 10, Status: "failed"})
	if err != nil {
		t.Fatalf("list dead letters: %v", err)
	}
	if len(deadLetters) != 1 {
		t.Fatalf("dead-letter rows = %#v, want exactly one", deadLetters)
	}
	dead := deadLetters[0]
	if dead.EventType != "payout.confirmed" ||
		dead.ReplayedFromDeliveryID != nil || dead.CompletedAt == nil ||
		dead.LastStatusCode == nil || *dead.LastStatusCode != http.StatusInternalServerError {
		t.Fatalf("dead-letter evidence = %#v", dead)
	}

	status = http.StatusOK

	replay, created, err := store.ReplayWebhookDelivery(
		t.Context(), dead.ID, "operator-key")
	if err != nil {
		t.Fatalf("replay dead letter: %v", err)
	}
	if !created || replay.Status != "pending" ||
		replay.ReplayedFromDeliveryID == nil || *replay.ReplayedFromDeliveryID != dead.ID ||
		replay.EventID != dead.EventID || replay.AttemptCount != 0 {
		t.Fatalf("replay delivery = %#v created=%v", replay, created)
	}
	if got := testutil.WebhookScalar(t, fixture.DB, `SELECT count(*) FROM webhook_deliveries WHERE id = ? AND replay_generation = 1`,
		replay.ID); got != 1 {
		t.Fatal("the replay is not the next generation of its event and endpoint")
	}

	repeat, repeatCreated, err := store.ReplayWebhookDelivery(
		t.Context(), dead.ID, "operator-key")
	if err != nil {
		t.Fatalf("repeat replay: %v", err)
	}
	if repeatCreated || repeat.ID != replay.ID {
		t.Fatalf("repeat replay created=%v id=%s, want the first replay %s",
			repeatCreated, repeat.ID, replay.ID)
	}
	if got := testutil.WebhookScalar(t, fixture.DB,
		`SELECT count(*) FROM webhook_deliveries`); got != 2 {
		t.Fatalf("delivery rows = %d, want the dead letter plus exactly one replay", got)
	}

	if got := testutil.WebhookScalar(t, fixture.DB, `
		SELECT count(*) FROM webhook_deliveries
		 WHERE id = ? AND status = 'failed' AND replay_generation = 0
	`, dead.ID); got != 1 {
		t.Fatal("the replay rewrote the failure it came from")
	}

	before := len(fixture.Deliveries())
	if err := fixture.Worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("deliver replay: %v", err)
	}
	if len(fixture.Deliveries()) != before+1 {
		t.Fatal("the replay was never dispatched to the endpoint")
	}
	if got := testutil.WebhookScalar(t, fixture.DB, `
		SELECT count(*) FROM webhook_deliveries
		 WHERE id = ? AND status = 'delivered' AND last_status_code = 200
	`, replay.ID); got != 1 {
		t.Fatal("the replay did not reach a delivered state")
	}

	// Owner 11-30: a delivered delivery is sent again too, as a new delivery of the same event.
	again, againCreated, err := store.ReplayWebhookDelivery(t.Context(), replay.ID, "console-key")
	if err != nil || !againCreated || again.ID == replay.ID || again.EventID != dead.EventID || again.Status != "pending" ||
		again.ReplayedFromDeliveryID == nil || *again.ReplayedFromDeliveryID != replay.ID {
		t.Fatalf("replaying a delivered delivery = %#v created=%v, %v", again, againCreated, err)
	}
	if got := testutil.WebhookScalar(t, fixture.DB, `
		SELECT count(*) FROM webhook_deliveries
		 WHERE (id = ? AND replay_generation = 2) OR (id = ? AND status = 'delivered')
	`, again.ID, replay.ID); got != 2 {
		t.Fatal("the delivered replay is not the next generation, or its source changed")
	}
	before = len(fixture.Deliveries())
	if err := fixture.Worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("deliver the delivered one again: %v", err)
	}
	sent := fixture.Deliveries()
	if len(sent) != before+1 {
		t.Fatal("the delivered delivery was never sent again")
	}
	first, second := sent[before-1].Headers, sent[before].Headers
	if second.Get("X-Fiatless-Delivery-Id") != again.ID.String() ||
		second.Get("X-Fiatless-Delivery-Id") == first.Get("X-Fiatless-Delivery-Id") ||
		second.Get("webhook-id") != dead.EventID.String() || first.Get("webhook-id") != dead.EventID.String() {
		t.Fatalf("sent again with delivery %q and event %q after %q and %q, want a new delivery id and the same event",
			second.Get("X-Fiatless-Delivery-Id"), second.Get("webhook-id"),
			first.Get("X-Fiatless-Delivery-Id"), first.Get("webhook-id"))
	}

	resolved, resolvedCreated, err := store.ReplayWebhookDelivery(
		t.Context(), dead.ID, "operator-key")
	if err != nil {
		t.Fatalf("replay after a successful replay: %v", err)
	}
	if resolvedCreated || resolved.ID != replay.ID || resolved.Status != "delivered" {
		t.Fatalf("replay after success = %#v created=%v", resolved, resolvedCreated)
	}
	if got := testutil.WebhookScalar(t, fixture.DB,
		`SELECT count(*) FROM webhook_deliveries`); got != 3 {
		t.Fatalf("delivery rows = %d after replaying a succeeded chain, want 3", got)
	}
	// Every replay made, failed or delivered, names its key; a repeat answered with an earlier one records nothing.
	var audit []string
	if err := fixture.DB.Raw(`
		SELECT actor_id || ' ' || target_id || ' ' || (after_state ->> 'replayed_from_delivery_id')
		       || ' ' || (after_state ->> 'event_id')
		  FROM audit_events WHERE action = 'webhook_delivery.replay' AND target_type = 'webhook_delivery'
		 ORDER BY occurred_at, id`).Scan(&audit).Error; err != nil {
		t.Fatal(err)
	}
	if want := []string{
		fmt.Sprintf("operator:operator-key %s %s %s", replay.ID, dead.ID, dead.EventID),
		fmt.Sprintf("operator:console-key %s %s %s", again.ID, replay.ID, dead.EventID),
	}; fmt.Sprint(audit) != fmt.Sprint(want) {
		t.Fatalf("replay audit rows = %q, want %q", audit, want)
	}

	if _, _, err := store.ReplayWebhookDelivery(
		t.Context(), uuid.New(), "operator-key",
	); !errors.Is(err, repositories.ErrExternalAPINotFound) {
		t.Fatalf("unknown delivery replay error = %v, want not found", err)
	}
}

// A conflict the API names by code, still an ErrExternalAPIConflict for callers that test the class.
func isConflict(err error, code string) bool {
	var conflict *repositories.ConflictError
	return errors.As(err, &conflict) && conflict.Code == code && errors.Is(err, repositories.ErrExternalAPIConflict)
}
