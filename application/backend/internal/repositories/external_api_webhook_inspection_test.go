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
	"gorm.io/gorm"
)

// At one below the limit, a registration made while another transaction holds the lock waits for it, then reads what it
// stored: a new URL is refused past the limit, and the URL just stored answers its row. The holder stays open, not
// raced: goroutines measure connection setup and hide the bug.
func TestWebhookEndpointQuotaIsSerialized(t *testing.T) {
	t.Parallel()
	const quota = 50
	db := testutil.NewPostgresDB(t)
	runtime := testutil.RuntimeRoleDB(t, db)
	store := repositoriestest.NewExternalStore(t, runtime)
	register := func(tx *gorm.DB, url string) (repositories.WebhookEndpointRecord, bool, error) {
		return repositoriestest.NewExternalStore(t, tx).RegisterWebhookEndpoint(t.Context(),
			repositories.RegisterWebhookEndpointParams{URL: url, RegisteredBy: "quota-test"})
	}
	for index := range quota - 1 {
		if _, _, err := register(runtime, fmt.Sprintf("https://quota.example.com/seed/%d", index)); err != nil {
			t.Fatalf("seed endpoint %d: %v", index, err)
		}
	}

	for _, tc := range []struct {
		name, holds, asks string
		bySQL             bool // the holder names the lock's key itself: a changed key would not wait for it
	}{
		{name: "the lock held by SQL", holds: "https://quota.example.com/a", asks: "https://quota.example.com/b", bySQL: true},
		{name: "two URLs at once", holds: "https://quota.example.com/c", asks: "https://quota.example.com/d"},
		{name: "one URL twice at once", holds: "https://quota.example.com/e", asks: "https://quota.example.com/e"},
	} {
		holder := runtime.Begin()
		t.Cleanup(func() { holder.Rollback() })
		var held repositories.WebhookEndpointRecord
		if tc.bySQL {
			held.ID = uuid.New()
			testutil.MustExec(t, holder, `SELECT pg_advisory_xact_lock(hashtextextended('fiatless:webhook_endpoint_quota', 0))`)
			testutil.MustExec(t, holder, `INSERT INTO webhook_endpoints (id, url) VALUES (?, ?)`, held.ID, tc.holds)
		} else {
			var err error
			if held, _, err = register(holder, tc.holds); err != nil {
				t.Fatalf("%s: the held registration: %v", tc.name, err)
			}
		}
		var (
			second  repositories.WebhookEndpointRecord
			created bool
			done    = make(chan error, 1)
		)
		go func() {
			var err error
			second, created, err = register(runtime, tc.asks)
			done <- err
		}()
		awaitLockWait(t, db, tc.name+": the second registration")
		if err := holder.Commit().Error; err != nil {
			t.Fatal(err)
		}
		err := <-done
		sameURL := tc.asks == tc.holds
		if sameURL && (err != nil || created || second.ID != held.ID) {
			t.Fatalf("%s = %+v, created %v, %v; want the first one's endpoint %s", tc.name, second, created, err, held.ID)
		}
		if !sameURL && !isConflict(err, "webhook_endpoint_limit_reached") {
			t.Fatalf("%s: the registration past the limit = %v, want webhook_endpoint_limit_reached", tc.name, err)
		}
		if active := countRows(t, db, `SELECT count(*) FROM webhook_endpoints WHERE status = 'active'`); active != quota {
			t.Fatalf("%s left %d active endpoints, want the limit %d", tc.name, active, quota)
		}
		if _, err := store.DisableWebhookEndpoint(t.Context(), held.ID, "quota-test"); err != nil {
			t.Fatal(err)
		}
	}
}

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

	// A delivered delivery is sent again too, as a new delivery of the same event.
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

	if _, err := store.DisableWebhookEndpoint(t.Context(), fixture.Endpoint.ID, "operator-key"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.ReplayWebhookDelivery(t.Context(), again.ID, "operator-key"); !isConflict(err,
		"webhook_endpoint_disabled") {
		t.Fatalf("a replay to a disabled endpoint = %v, want webhook_endpoint_disabled", err)
	}
	if got := testutil.WebhookScalar(t, fixture.DB, `SELECT count(*) FROM webhook_deliveries`); got != 3 {
		t.Fatalf("delivery rows = %d after a replay to a disabled endpoint, want 3", got)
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
