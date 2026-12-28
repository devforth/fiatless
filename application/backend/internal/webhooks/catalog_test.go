package webhooks_test

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/webhooks"
)

// Each family's events carry this aggregate; the docs site has one page per family.
var eventAggregates = map[string]string{
	"wallet":       "deposit_wallet",
	"transaction":  "chain_transaction",
	"held_payment": "chain_transaction",
	"payout":       "withdrawal",
	"endpoint":     webhooks.TestEventAggregate,
}

func loadCatalog(t *testing.T) testutil.OpenAPIDocument {
	t.Helper()
	catalog, err := testutil.WebhookCatalog()
	if err != nil {
		t.Fatalf("load %s: %v", testutil.WebhookCatalogPath, err)
	}
	return catalog
}

func catalogEventTypes(catalog testutil.OpenAPIDocument) []string {
	events, _ := catalog.Root["webhooks"].(map[string]any)
	types := make([]string, 0, len(events))
	for eventType := range events {
		types = append(types, eventType)
	}
	sort.Strings(types)
	return types
}

// A media type's example, keyed "example", or each named example's value, nil where it has none.
func mediaExamples(media map[string]any) map[string]map[string]any {
	if example, ok := media["example"].(map[string]any); ok {
		return map[string]map[string]any{"example": example}
	}
	named, _ := media["examples"].(map[string]any)
	examples := make(map[string]map[string]any, len(named))
	for name, entry := range named {
		object, _ := entry.(map[string]any)
		value, _ := object["value"].(map[string]any)
		examples[name] = value
	}
	return examples
}

func family(eventType string) string {
	name, _, _ := strings.Cut(eventType, ".")
	return name
}

// The data schema an event body reaches through its data property, and the $ref naming it.
func eventDataSchema(catalog testutil.OpenAPIDocument, eventType string) (string, map[string]any, error) {
	body, err := catalog.Resolve(catalog.WebhookSchema(eventType))
	if err != nil {
		return "", nil, err
	}
	branches, _ := body["allOf"].([]any)
	for _, branch := range branches {
		part, err := catalog.Resolve(branch.(map[string]any))
		if err != nil {
			return "", nil, err
		}
		properties, _ := part["properties"].(map[string]any)
		data, _ := properties["data"].(map[string]any)
		if ref, ok := data["$ref"].(string); ok {
			schema, err := catalog.Resolve(data)
			return ref, schema, err
		}
	}
	return "", nil, fmt.Errorf("%s reaches no data schema through a $ref", eventType)
}

func TestTheCatalogDocumentsEveryEventWithAValidExample(t *testing.T) {
	catalog := loadCatalog(t)
	types := catalogEventTypes(catalog)
	if len(types) == 0 {
		t.Fatalf("%s documents no events", testutil.WebhookCatalogPath)
	}
	dataOf := map[string]string{}
	for _, eventType := range types {
		aggregate, known := eventAggregates[family(eventType)]
		if !known || !webhooks.Delivered(aggregate) && eventType != webhooks.TestEvent {
			t.Errorf("%s: the family %q is not one a merchant receives", eventType, family(eventType))
			continue
		}
		operation := catalog.Root["webhooks"].(map[string]any)[eventType].(map[string]any)["post"].(map[string]any)
		if operation["summary"] == nil || operation["description"] == nil {
			t.Errorf("%s: a summary and a one-line description are both required", eventType)
		}
		media := operation["requestBody"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)
		examples := mediaExamples(media)
		if len(examples) == 0 {
			t.Errorf("%s has no example", eventType)
			continue
		}
		for name, example := range examples {
			if example == nil {
				t.Errorf("%s example %s has no value", eventType, name)
				continue
			}
			// Round-trip through JSON so the example is judged as a receiver decodes it.
			encoded, err := json.Marshal(example)
			if err != nil {
				t.Fatalf("%s: encode example %s: %v", eventType, name, err)
			}
			var decoded any
			if err := json.Unmarshal(encoded, &decoded); err != nil {
				t.Fatalf("%s: decode example %s: %v", eventType, name, err)
			}
			for _, problem := range catalog.Validate(decoded, catalog.WebhookSchema(eventType), "$") {
				t.Errorf("%s example %s: %s", eventType, name, problem)
			}
			// The envelope names nothing but the event: data's id says what changed.
			data, _ := example["data"].(map[string]any)
			if example["type"] != eventType || data[family(eventType)+"_id"] == nil {
				t.Errorf("%s example %s is typed %v with data %v, want %s naming its %s_id",
					eventType, name, example["type"], data, eventType, family(eventType))
			}
		}
		ref, _, err := eventDataSchema(catalog, eventType)
		if err != nil {
			t.Errorf("%v", err)
			continue
		}
		if previous, seen := dataOf[family(eventType)]; seen && previous != ref {
			t.Errorf("%s uses %s, but its family uses %s: a family shares one data schema", eventType, ref, previous)
		}
		dataOf[family(eventType)] = ref
	}
	for name := range eventAggregates {
		if dataOf[name] == "" {
			t.Errorf("the catalog documents no %s.* event", name)
		}
	}
}

// An endpoint may choose every type the catalog documents but the test event, in the order the spec's
// WebhookEventType and facts.json list them.
func TestTheChoosableEventTypesAreTheCatalogsAndTheSpecs(t *testing.T) {
	want := slices.DeleteFunc(catalogEventTypes(loadCatalog(t)), func(eventType string) bool {
		return eventType == webhooks.TestEvent
	})
	if got := slices.Sorted(slices.Values(webhooks.EventTypes)); !slices.Equal(got, want) {
		t.Errorf("webhooks.EventTypes holds %v, want the catalog's %v", got, want)
	}
	spec, err := testutil.LoadOpenAPIDocument("api/fiatless-v1.yaml")
	if err != nil {
		t.Fatal(err)
	}
	schemas, _ := spec.Root["components"].(map[string]any)["schemas"].(map[string]any)
	choosable, _ := schemas["WebhookEventType"].(map[string]any)
	enum, _ := choosable["enum"].([]any)
	var listed []string
	for _, value := range enum {
		listed = append(listed, fmt.Sprint(value))
	}
	if !slices.Equal(listed, webhooks.EventTypes) {
		t.Errorf("the spec's WebhookEventType lists %v, want webhooks.EventTypes %v in its order", listed, webhooks.EventTypes)
	}
}

func TestOnlyCustomerAddressPaymentAndPayoutEventsAreDelivered(t *testing.T) {
	for aggregate, want := range map[string]bool{
		"deposit_wallet": true, "chain_transaction": true, "withdrawal": true,
		"main_wallet": false, "evm_sweep_leg_execution": false, "": false, webhooks.TestEventAggregate: false,
	} {
		if got := webhooks.Delivered(aggregate); got != want {
			t.Errorf("Delivered(%q) = %v, want %v", aggregate, got, want)
		}
	}

	db := testutil.NewPostgresDB(t)
	testutil.MustExec(t, db, `
		INSERT INTO webhook_endpoints (id, url)
		VALUES (gen_random_uuid(), 'https://merchant.example.com/hook')`)
	aggregates := []string{"deposit_wallet", "chain_transaction", "withdrawal", "main_wallet", "evm_sweep_leg_execution"}
	for _, aggregate := range aggregates {
		insertOutboxEvent(t, db, "fanout:"+aggregate, "fixture."+aggregate, aggregate, `{"fixture": true}`)
	}

	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := webhooks.NewStore(runtime)
		if err != nil {
			t.Fatal(err)
		}
		published, err := store.FanOut(t.Context(), 100)
		if err != nil {
			t.Fatalf("fan out as the runtime role: %v", err)
		}
		if published != len(aggregates) {
			t.Fatalf("published %d events, want all %d, delivered or not", published, len(aggregates))
		}
	})

	var delivered []string
	if err := db.Raw(`
		SELECT event.aggregate_type
		  FROM webhook_deliveries AS delivery
		  JOIN outbox_events AS event ON event.id = delivery.outbox_event_id
		 ORDER BY event.aggregate_type
	`).Scan(&delivered).Error; err != nil {
		t.Fatal(err)
	}
	if want := []string{"chain_transaction", "deposit_wallet", "withdrawal"}; strings.Join(delivered, ",") != strings.Join(want, ",") {
		t.Fatalf("deliveries went to %v, want exactly %v", delivered, want)
	}
}

type recordingTB struct {
	testing.TB
	errors []string
}

func (r *recordingTB) Helper() {}

func (r *recordingTB) Errorf(format string, args ...any) {
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}

func insertOutboxEvent(t *testing.T, db *gorm.DB, key, eventType, aggregateType, payload string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO outbox_events (
			id, deduplication_key, event_type, aggregate_type,
			aggregate_id, payload, occurred_at, created_at
		) VALUES (?, ?, ?, ?, ?, ?::jsonb, clock_timestamp(), clock_timestamp())
	`, id, key, eventType, aggregateType, id.String(), payload)
	return id
}

// Registered after NewPostgresDB, so it runs before that cleanup checks the table.
func removeAfterTest(t *testing.T, db *gorm.DB, ids ...uuid.UUID) {
	t.Cleanup(func() {
		if err := db.Exec(`DELETE FROM outbox_events WHERE id IN ?`, ids).Error; err != nil {
			t.Errorf("remove the deliberately bad events: %v", err)
		}
	})
}

func exampleData(t *testing.T, catalog testutil.OpenAPIDocument, eventType string) map[string]any {
	t.Helper()
	operation := catalog.Root["webhooks"].(map[string]any)[eventType].(map[string]any)["post"].(map[string]any)
	example := operation["requestBody"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)["example"].(map[string]any)
	encoded, err := json.Marshal(example["data"])
	if err != nil {
		t.Fatal(err)
	}
	var data map[string]any
	if err := json.Unmarshal(encoded, &data); err != nil {
		t.Fatal(err)
	}
	return data
}

func encode(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func TestTheCheckRefusesUnknownMissingAndMistypedData(t *testing.T) {
	catalog := loadCatalog(t)
	db := testutil.NewPostgresDB(t)

	extra := exampleData(t, catalog, "payout.broadcast")
	extra["broadcast_attempt_id"] = uuid.NewString()
	missing := exampleData(t, catalog, "transaction.detected")
	delete(missing, "generation")
	mistyped := exampleData(t, catalog, "transaction.reverted")
	mistyped["generation"] = "2"
	renamed := exampleData(t, catalog, "payout.queued")
	renamed["chain_asset_id"] = renamed["asset_id"]
	delete(renamed, "asset_id")
	amountless := exampleData(t, catalog, "payout.confirming")
	delete(amountless, "amount")

	removeAfterTest(t, db,
		insertOutboxEvent(t, db, "check:valid", "payout.confirmed", "withdrawal",
			encode(t, exampleData(t, catalog, "payout.confirmed"))),
		insertOutboxEvent(t, db, "check:extra", "payout.broadcast", "withdrawal", encode(t, extra)),
		insertOutboxEvent(t, db, "check:missing", "transaction.detected", "chain_transaction", encode(t, missing)),
		insertOutboxEvent(t, db, "check:mistyped", "transaction.reverted", "chain_transaction", encode(t, mistyped)),
		insertOutboxEvent(t, db, "check:renamed", "payout.queued", "withdrawal", encode(t, renamed)),
		insertOutboxEvent(t, db, "check:amountless", "payout.confirming", "withdrawal", encode(t, amountless)),
		insertOutboxEvent(t, db, "check:undocumented", "payout.renamed", "withdrawal",
			encode(t, exampleData(t, catalog, "payout.queued"))),
	)

	observed := t.TempDir()
	t.Setenv(testutil.WebhookObservedEnv, observed)
	recorder := &recordingTB{TB: t}
	testutil.CheckWebhookEvents(recorder, db)
	if files, err := os.ReadDir(observed); err != nil || len(files) != 0 {
		t.Errorf("a refused event or the check's own example counted as emitted: %v, %v", files, err)
	}
	want := map[string][]string{
		"payout.broadcast (key check:extra)":        {"additional properties 'broadcast_attempt_id' not allowed"},
		"transaction.detected (key check:missing)":  {"missing property 'generation'"},
		"transaction.reverted (key check:mistyped)": {"at '/data/generation': got string, want integer"},
		"payout.queued (key check:renamed)":         {"missing property 'asset_id'", "additional properties 'chain_asset_id'"},
		"payout.confirming (key check:amountless)":  {"missing property 'amount'"},
		"payout.renamed (key check:undocumented)":   {"is not in api/fiatless-v1-webhooks.yaml"},
	}
	for event, reasons := range want {
		at := slices.IndexFunc(recorder.errors, func(reported string) bool {
			return strings.HasPrefix(reported, "webhook event "+event)
		})
		for _, reason := range reasons {
			if at < 0 || !strings.Contains(recorder.errors[at], reason) {
				t.Errorf("the check did not say of %s: %s", event, reason)
			}
		}
	}
	if len(recorder.errors) != len(want) {
		t.Errorf("the check reported %d events, want %d", len(recorder.errors), len(want))
	}
	if t.Failed() {
		t.Logf("it reported:\n%s", strings.Join(recorder.errors, "\n"))
	}
}
