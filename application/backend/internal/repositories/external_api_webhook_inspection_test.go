package repositories_test

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

// TestWebhookEndpointQuotaIsSerialized.
//
// Registration used to count active endpoints and then insert. Both statements
// ran inside one READ COMMITTED transaction, but neither locked anything the
// competing insert would conflict with, so two requests arriving together at
// the limit both read the same count, both passed, and both inserted. The
// project ended up over quota permanently, with no error anywhere — and
// (project_id, url) does not help, because the two requests carry different
// URLs.
//
// The proof is deterministic rather than a goroutine race, because a goroutine
// race here measures connection setup latency: whichever caller already holds a
// pooled connection commits before the others finish authenticating, and the
// bug hides. Two explicit transactions state the invariant directly — while one
// registration is in flight, a second registration for the same project must
// WAIT, and must then observe the committed count. That is exactly what
// migration 77's per-project advisory lock buys, and it holds for every writer,
// including ones that never call this package.
func TestWebhookEndpointQuotaIsSerialized(t *testing.T) {
	const quota = 20
	db := testutil.NewPostgresDB(t)
	store := newExternalStore(t, db)

	for index := 0; index < quota-1; index++ {
		if _, _, err := store.RegisterWebhookEndpoint(
			t.Context(), defaultExternalProjectID, repositories.RegisterWebhookEndpointParams{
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

	// The first registration takes the last free slot and stays open.
	holder, err := first.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback()
	if _, err := holder.ExecContext(t.Context(), insertWebhookEndpointSQL,
		uuid.New(), defaultExternalProjectID, "https://quota.example.com/holder"); err != nil {
		t.Fatalf("first registration: %v", err)
	}

	// The second must block on it. lock_timeout turns "blocked" into an
	// observable error instead of a hang; without serialization this INSERT
	// would simply succeed and put the project over quota.
	blocked, err := second.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := blocked.ExecContext(t.Context(), "SET LOCAL lock_timeout = '2s'"); err != nil {
		t.Fatal(err)
	}
	_, err = blocked.ExecContext(t.Context(), insertWebhookEndpointSQL,
		uuid.New(), defaultExternalProjectID, "https://quota.example.com/contender")
	_ = blocked.Rollback()
	var blockedErr *pgconn.PgError
	if !errors.As(err, &blockedErr) || blockedErr.Code != "55P03" {
		t.Fatalf("concurrent registration error = %v, want lock_not_available (55P03): "+
			"the second insert did not wait for the first", err)
	}

	// Once the first commits, the second sees the full count and is refused —
	// through the ordinary Go path, with the public conflict error.
	if err := holder.Commit(); err != nil {
		t.Fatalf("commit first registration: %v", err)
	}
	if _, _, err := store.RegisterWebhookEndpoint(
		t.Context(), defaultExternalProjectID, repositories.RegisterWebhookEndpointParams{
			URL:          "https://quota.example.com/contender",
			RegisteredBy: "quota-test",
		}); !errors.Is(err, repositories.ErrExternalAPIConflict) {
		t.Fatalf("over-quota registration error = %v, want a conflict", err)
	}

	var active int64
	if err := db.Raw(`
		SELECT count(*) FROM webhook_endpoints
		 WHERE project_id = ? AND status = 'active'
	`, defaultExternalProjectID).Scan(&active).Error; err != nil {
		t.Fatal(err)
	}
	if active != quota {
		t.Fatalf("project holds %d active endpoints, want exactly the quota %d", active, quota)
	}
}

const insertWebhookEndpointSQL = `
	INSERT INTO webhook_endpoints (
		id, project_id, url, description, secret_version, status,
		created_by, created_at, updated_at
	) VALUES ($1, $2, $3, NULL, 1, 'active', 'quota-test', now(), now())`

// TestWebhookDeliveryInspectionAndIdempotentReplay.
//
// Delivery used to be unobservable and unreplayable: an integrator that missed
// an event could not tell "never dispatched" from "dispatched twelve times and
// refused", and a dead letter was final because migration 29 makes terminal
// rows immutable and (event, endpoint) unique.
//
// A replay is therefore a NEW delivery at the next generation, which leaves the
// failure evidence intact and makes the operation idempotent by identity rather
// than by convention.
func TestWebhookDeliveryInspectionAndIdempotentReplay(t *testing.T) {
	status := http.StatusInternalServerError
	fixture := newWebhookFixture(t, func() int { return status })
	store := newExternalStore(t, fixture.db)
	fixture.emitEvent(t, "withdrawal.confirmed", `{"amount":"1"}`)

	// One real attempt, then jump the attempt counter to the last one so the
	// next failure dead-letters instead of costing eleven more HTTP calls.
	if err := fixture.worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("first attempt: %v", err)
	}
	if err := fixture.db.Exec(`
		UPDATE webhook_deliveries
		   SET attempt_count = max_attempts - 1,
		       next_attempt_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE project_id = ? AND status = 'pending'
	`, outboundDefaultProjectID).Error; err != nil {
		t.Fatalf("advance attempts: %v", err)
	}
	if err := fixture.worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("final attempt: %v", err)
	}

	deadLetters, err := store.ListWebhookDeliveries(
		t.Context(), outboundDefaultProjectID,
		repositories.WebhookDeliveryListQuery{Limit: 10, Status: "failed"})
	if err != nil {
		t.Fatalf("list dead letters: %v", err)
	}
	if len(deadLetters) != 1 {
		t.Fatalf("dead-letter rows = %#v, want exactly one", deadLetters)
	}
	dead := deadLetters[0]
	if dead.EventType != "withdrawal.confirmed" || dead.ReplayGeneration != 0 ||
		dead.ReplayedFromDeliveryID != nil || dead.TerminalAt == nil ||
		dead.LastStatusCode == nil || *dead.LastStatusCode != http.StatusInternalServerError {
		t.Fatalf("dead-letter evidence = %#v", dead)
	}

	// The endpoint recovers before the replay is dispatched.
	status = http.StatusOK

	replay, created, err := store.ReplayWebhookDelivery(
		t.Context(), outboundDefaultProjectID, dead.ID, "operator-key")
	if err != nil {
		t.Fatalf("replay dead letter: %v", err)
	}
	if !created || replay.Status != "pending" || replay.ReplayGeneration != 1 ||
		replay.ReplayedFromDeliveryID == nil || *replay.ReplayedFromDeliveryID != dead.ID ||
		replay.EventID != dead.EventID || replay.AttemptCount != 0 {
		t.Fatalf("replay delivery = %#v created=%v", replay, created)
	}

	// Invoking it twice must not queue a second delivery.
	repeat, repeatCreated, err := store.ReplayWebhookDelivery(
		t.Context(), outboundDefaultProjectID, dead.ID, "operator-key")
	if err != nil {
		t.Fatalf("repeat replay: %v", err)
	}
	if repeatCreated || repeat.ID != replay.ID {
		t.Fatalf("repeat replay created=%v id=%s, want the first replay %s",
			repeatCreated, repeat.ID, replay.ID)
	}
	if got := webhookScalar(t, fixture.db,
		`SELECT count(*) FROM webhook_deliveries WHERE project_id = ?`,
		outboundDefaultProjectID); got != 2 {
		t.Fatalf("delivery rows = %d, want the dead letter plus exactly one replay", got)
	}

	// The dead letter itself is untouched evidence.
	if got := webhookScalar(t, fixture.db, `
		SELECT count(*) FROM webhook_deliveries
		 WHERE id = ? AND status = 'failed' AND replay_generation = 0
	`, dead.ID); got != 1 {
		t.Fatal("the replay rewrote the failure it came from")
	}

	// The replay is a real delivery, not a bookkeeping row.
	before := len(fixture.deliveries())
	if err := fixture.worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("deliver replay: %v", err)
	}
	if len(fixture.deliveries()) != before+1 {
		t.Fatal("the replay was never dispatched to the endpoint")
	}
	if got := webhookScalar(t, fixture.db, `
		SELECT count(*) FROM webhook_deliveries
		 WHERE id = ? AND status = 'delivered' AND last_status_code = 200
	`, replay.ID); got != 1 {
		t.Fatal("the replay did not reach a delivered state")
	}

	// A delivery that already succeeded must never be sent again...
	if _, _, err := store.ReplayWebhookDelivery(
		t.Context(), outboundDefaultProjectID, replay.ID, "operator-key",
	); !errors.Is(err, repositories.ErrExternalAPIConflict) {
		t.Fatalf("replaying a delivered delivery error = %v, want a conflict", err)
	}
	// ...and neither may the dead letter whose replay succeeded: it resolves to
	// the delivered generation and dispatches nothing.
	resolved, resolvedCreated, err := store.ReplayWebhookDelivery(
		t.Context(), outboundDefaultProjectID, dead.ID, "operator-key")
	if err != nil {
		t.Fatalf("replay after a successful replay: %v", err)
	}
	if resolvedCreated || resolved.ID != replay.ID || resolved.Status != "delivered" {
		t.Fatalf("replay after success = %#v created=%v", resolved, resolvedCreated)
	}
	if got := webhookScalar(t, fixture.db,
		`SELECT count(*) FROM webhook_deliveries WHERE project_id = ?`,
		outboundDefaultProjectID); got != 2 {
		t.Fatalf("delivery rows = %d after replaying a succeeded chain, want 2", got)
	}

	// Another project cannot inspect or replay this one's deliveries.
	otherProject := seedDurableProject(t, fixture.db, "webhook-inspection-isolation")
	foreign, err := store.ListWebhookDeliveries(t.Context(), otherProject.ID,
		repositories.WebhookDeliveryListQuery{Limit: 10})
	if err != nil || len(foreign) != 0 {
		t.Fatalf("cross-project delivery list = %#v, err=%v", foreign, err)
	}
	if _, _, err := store.ReplayWebhookDelivery(
		t.Context(), otherProject.ID, dead.ID, "operator-key",
	); !errors.Is(err, repositories.ErrExternalAPINotFound) {
		t.Fatalf("cross-project replay error = %v, want not found", err)
	}
	if _, _, err := store.ReplayWebhookDelivery(
		t.Context(), outboundDefaultProjectID, uuid.New(), "operator-key",
	); !errors.Is(err, repositories.ErrExternalAPINotFound) {
		t.Fatalf("unknown delivery replay error = %v, want not found", err)
	}
}
