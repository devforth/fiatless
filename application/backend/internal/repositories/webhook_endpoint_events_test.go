package repositories_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

// A new endpoint gets every type unless it chooses; the same URL again sets what it sends and keeps what it leaves out,
// and a change it does not make writes nothing.
func TestAnEndpointChoosesItsEventsAndItsURLAgainSetsWhatItSends(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	store := repositoriestest.NewExternalStore(t, db)
	register := func(url string, settings repositories.WebhookEndpointSettings) repositories.WebhookEndpointRecord {
		t.Helper()
		record, _, err := store.RegisterWebhookEndpoint(t.Context(), repositories.RegisterWebhookEndpointParams{
			URL: url, RegisteredBy: "events-test", WebhookEndpointSettings: settings,
		})
		if err != nil {
			t.Fatalf("register %s: %v", url, err)
		}
		return record
	}
	if record := register("https://merchant.example.com/default", repositories.WebhookEndpointSettings{}); record.Events != nil {
		t.Fatalf("a new endpoint that chose nothing receives %v, want every type", record.Events)
	}
	chosen := register("https://merchant.example.com/chosen", repositories.WebhookEndpointSettings{
		Events: &[]string{"payout.failed", "transaction.detected", "payout.failed"}})
	if want := []string{"transaction.detected", "payout.failed"}; !slices.Equal(chosen.Events, want) {
		t.Fatalf("stored events %v, want %v in the catalog's order, each once", chosen.Events, want)
	}
	if again := register("https://merchant.example.com/chosen", repositories.WebhookEndpointSettings{}); again.ID != chosen.ID ||
		!slices.Equal(again.Events, chosen.Events) || !again.UpdatedAt.Equal(chosen.UpdatedAt) {
		t.Fatalf("registering again with nothing changed it: %+v", again)
	}
	described := register("https://merchant.example.com/chosen", repositories.WebhookEndpointSettings{
		Description: new("order service")})
	if described.Description == nil || *described.Description != "order service" ||
		!slices.Equal(described.Events, chosen.Events) || !described.UpdatedAt.After(chosen.UpdatedAt) {
		t.Fatalf("registering again with a description = %+v, want it set and the events kept", described)
	}
	if every := register("https://merchant.example.com/chosen", repositories.WebhookEndpointSettings{
		Events: new([]string(nil))}); every.Events != nil || every.Description == nil {
		t.Fatalf("registering again with events null = %+v, want every type and the description kept", every)
	}
	if audited := countRows(t, db, `SELECT count(*) FROM audit_events WHERE action = 'webhook_endpoint.update'`); audited != 2 {
		t.Fatalf("%d update audit rows, want one per change: the description, then every type", audited)
	}

	for name, refused := range map[string]struct {
		events []string
		field  string
	}{
		"an empty list":   {[]string{}, "events"},
		"an unknown type": {[]string{"payout.failed", "payout.refunded"}, "events[1]"},
		"the test event":  {[]string{"endpoint.test"}, "events[0]"},
	} {
		_, _, err := store.RegisterWebhookEndpoint(t.Context(), repositories.RegisterWebhookEndpointParams{
			URL: "https://merchant.example.com/" + strings.ReplaceAll(name, " ", "-"), RegisteredBy: "events-test",
			WebhookEndpointSettings: repositories.WebhookEndpointSettings{Events: &refused.events}})
		var field *repositories.FieldError
		if !errors.As(err, &field) || field.Field != refused.field || !errors.Is(err, repositories.ErrExternalAPIInvalid) {
			t.Errorf("%s: error %v, want a refusal naming %s", name, err, refused.field)
		}
	}
	if endpoints := countRows(t, db, `SELECT count(*) FROM webhook_endpoints`); endpoints != 2 {
		t.Fatalf("%d endpoints, want the two the refusals left alone", endpoints)
	}
}

// The update call sets what it sends on an active endpoint, by id; a disabled one stays as it was.
func TestTheUpdateCallChangesOnlyWhatItSends(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	store := repositoriestest.NewExternalStore(t, db)
	created, _, err := store.RegisterWebhookEndpoint(t.Context(), repositories.RegisterWebhookEndpointParams{
		URL: "https://merchant.example.com/update", RegisteredBy: "events-test",
		WebhookEndpointSettings: repositories.WebhookEndpointSettings{Description: new("before")}})
	if err != nil {
		t.Fatal(err)
	}
	updated, err := store.UpdateWebhookEndpoint(t.Context(), created.ID, repositories.WebhookEndpointSettings{
		Events: &[]string{"payout.confirmed"}}, "events-key")
	if err != nil || !slices.Equal(updated.Events, []string{"payout.confirmed"}) || updated.Description == nil ||
		*updated.Description != "before" {
		t.Fatalf("update = %+v, %v; want the events set and the description kept", updated, err)
	}
	cleared, err := store.UpdateWebhookEndpoint(t.Context(), created.ID, repositories.WebhookEndpointSettings{
		Description: new("")}, "events-key")
	if err != nil || cleared.Description != nil || !slices.Equal(cleared.Events, updated.Events) {
		t.Fatalf("clearing the description = %+v, %v", cleared, err)
	}
	var audit []string
	if err := db.Raw(`SELECT actor_id || ' ' || before_state::text || ' ' || after_state::text FROM audit_events
		WHERE action = 'webhook_endpoint.update' ORDER BY occurred_at, id`).Scan(&audit).Error; err != nil {
		t.Fatal(err)
	}
	if want := []string{
		`operator:events-key {"events": null} {"events": ["payout.confirmed"]}`,
		`operator:events-key {"description": "before"} {"description": null}`,
	}; !slices.Equal(audit, want) {
		t.Fatalf("audit rows %q, want %q", audit, want)
	}

	if _, err := store.DisableWebhookEndpoint(t.Context(), created.ID, "events-key"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateWebhookEndpoint(t.Context(), created.ID, repositories.WebhookEndpointSettings{
		Events: new([]string(nil))}, "events-key"); !isConflict(err, "webhook_endpoint_disabled") {
		t.Fatalf("updating a disabled endpoint = %v, want webhook_endpoint_disabled", err)
	}
	if _, err := store.UpdateWebhookEndpoint(t.Context(), uuid.New(), repositories.WebhookEndpointSettings{
		Events: new([]string(nil))}, "events-key"); !errors.Is(err, repositories.ErrExternalAPINotFound) {
		t.Fatalf("updating an unknown endpoint = %v, want not found", err)
	}
}

// The schema refuses what the store never writes: an empty list and a NULL type, each by the events CHECK.
func TestTheSchemaRefusesAnEmptyOrHoledEventsList(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	testutil.MustExec(t, db, `INSERT INTO webhook_endpoints (id, url, events)
		VALUES (gen_random_uuid(), 'https://merchant.example.com/one', '{payout.failed}')`)
	for name, events := range map[string]string{"an empty list": "{}", "a NULL type": "{payout.failed,NULL}"} {
		err := db.Exec(`INSERT INTO webhook_endpoints (id, url, events)
			VALUES (gen_random_uuid(), ?, ?::text[])`,
			"https://merchant.example.com/"+strings.ReplaceAll(name, " ", "-"), events).Error
		testutil.RequireRefusal(t, err, "23514", "ck_webhook_endpoints_events", name)
	}
}
