package webhooks_test

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/testutil"
	"fiatless/internal/webhooks"
)

// Each family's events carry this aggregate; the docs site has one page per family.
var eventAggregates = map[string]string{
	"wallet":      "deposit_wallet",
	"transaction": "chain_transaction",
	"payout":      "withdrawal",
	"endpoint":    webhooks.TestEventAggregate,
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

// The paths testutil records for emitted data: object keys, "[]" for array items.
func documentedDataPaths(catalog testutil.OpenAPIDocument, schema map[string]any, prefix string) []string {
	var paths []string
	properties, _ := schema["properties"].(map[string]any)
	for name, raw := range properties {
		property, _ := catalog.Resolve(raw.(map[string]any))
		paths = append(paths, prefix+name)
		if items, ok := property["items"].(map[string]any); ok {
			item, _ := catalog.Resolve(items)
			paths = append(paths, documentedDataPaths(catalog, item, prefix+name+"[].")...)
		}
		if property["properties"] != nil {
			paths = append(paths, documentedDataPaths(catalog, property, prefix+name+".")...)
		}
	}
	sort.Strings(paths)
	return paths
}

// Check 2: a documented event type, or a family's data property, that no test emitted.
func webhookCoverageGaps(catalog testutil.OpenAPIDocument, observed map[string]bool) ([]string, error) {
	var gaps []string
	emittedPaths := map[string]map[string]bool{}
	for line := range observed {
		eventType, path, found := strings.Cut(line, " ")
		if !found {
			continue
		}
		if emittedPaths[family(eventType)] == nil {
			emittedPaths[family(eventType)] = map[string]bool{}
		}
		emittedPaths[family(eventType)][path] = true
	}
	checked := map[string]bool{}
	for _, eventType := range catalogEventTypes(catalog) {
		if !observed[eventType] {
			gaps = append(gaps, fmt.Sprintf("no test emitted %s", eventType))
		}
		ref, schema, err := eventDataSchema(catalog, eventType)
		if err != nil {
			return nil, err
		}
		if checked[ref] {
			continue
		}
		checked[ref] = true
		for _, path := range documentedDataPaths(catalog, schema, "") {
			if !emittedPaths[family(eventType)][path] {
				gaps = append(gaps, fmt.Sprintf("no test emitted %s.* data property %s", family(eventType), path))
			}
		}
	}
	sort.Strings(gaps)
	return gaps, nil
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
			if example["type"] != eventType || example["aggregate_type"] != aggregate {
				t.Errorf("%s example %s is typed %v on %v, want %s on %s",
					eventType, name, example["type"], example["aggregate_type"], eventType, aggregate)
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
		INSERT INTO webhook_endpoints (id, url, created_by)
		VALUES (gen_random_uuid(), 'https://merchant.example.com/hook', 'catalog-test')`)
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
			aggregate_id, schema_version, payload, occurred_at, available_at, created_at
		) VALUES (?, ?, ?, ?, ?, 1, ?::jsonb, clock_timestamp(), clock_timestamp(), clock_timestamp())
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

// Check 1 runs in every DB test's cleanup: a test that leaves an undocumented event fails, naming it.
func TestADBTestThatEmitsAnUndocumentedEventFails(t *testing.T) {
	testutil.NeedsPostgres(t)
	const child = "FIATLESS_WEBHOOK_CHECK_CHILD"
	if os.Getenv(child) == "1" {
		db := testutil.NewPostgresDB(t)
		insertOutboxEvent(t, db, "check:child", "withdrawal.renamed", "withdrawal", `{"withdrawal_id": "x"}`)
		return
	}
	command := exec.Command(os.Args[0], "-test.run=^TestADBTestThatEmitsAnUndocumentedEventFails$", "-test.count=1")
	command.Env = append(os.Environ(), child+"=1")
	output, err := command.CombinedOutput()
	want := "webhook event withdrawal.renamed (key check:child) is not in api/fiatless-v1-webhooks.yaml"
	if err == nil || !strings.Contains(string(output), want) || !strings.Contains(string(output), "--- FAIL") {
		t.Fatalf("the test that left an undocumented event did not fail naming it (err %v):\n%s", err, output)
	}
}

func TestTheCheckFailsATestThatEmitsAnUndocumentedEvent(t *testing.T) {
	catalog := loadCatalog(t)
	db := testutil.NewPostgresDB(t)
	id := insertOutboxEvent(t, db, "check:undocumented", "withdrawal.renamed", "withdrawal",
		encode(t, exampleData(t, catalog, "payout.queued")))
	removeAfterTest(t, db, id)

	recorder := &recordingTB{TB: t}
	testutil.CheckWebhookEvents(recorder, db)
	want := "webhook event withdrawal.renamed (key check:undocumented) is not in api/fiatless-v1-webhooks.yaml"
	if len(recorder.errors) != 1 || !strings.Contains(recorder.errors[0], want) {
		t.Fatalf("the check reported %q, want one error containing %q", recorder.errors, want)
	}
}

func TestTheCheckRefusesUnknownMissingAndMistypedData(t *testing.T) {
	catalog := loadCatalog(t)
	db := testutil.NewPostgresDB(t)

	extra := exampleData(t, catalog, "payout.broadcast")
	extra["broadcast_attempt_id"] = uuid.NewString()
	missing := exampleData(t, catalog, "transaction.confirmed")
	delete(missing, "canonicality_generation")
	mistyped := exampleData(t, catalog, "transaction.reverted")
	mistyped["canonicality_generation"] = "2"
	renamed := exampleData(t, catalog, "payout.queued")
	renamed["chain_asset_id"] = renamed["asset_id"]
	delete(renamed, "asset_id")
	amountless := exampleData(t, catalog, "payout.reorg_detected")
	delete(amountless, "amount")

	removeAfterTest(t, db,
		insertOutboxEvent(t, db, "check:valid", "payout.confirmed", "withdrawal",
			encode(t, exampleData(t, catalog, "payout.confirmed"))),
		insertOutboxEvent(t, db, "check:extra", "payout.broadcast", "withdrawal", encode(t, extra)),
		insertOutboxEvent(t, db, "check:missing", "transaction.confirmed", "chain_transaction", encode(t, missing)),
		insertOutboxEvent(t, db, "check:mistyped", "transaction.reverted", "chain_transaction", encode(t, mistyped)),
		insertOutboxEvent(t, db, "check:renamed", "payout.queued", "withdrawal", encode(t, renamed)),
		insertOutboxEvent(t, db, "check:amountless", "payout.reorg_detected", "withdrawal", encode(t, amountless)),
		insertOutboxEvent(t, db, "check:aggregate", "wallet.deposit_credited", "withdrawal",
			encode(t, exampleData(t, catalog, "wallet.deposit_credited"))),
	)

	recorder := &recordingTB{TB: t}
	testutil.CheckWebhookEvents(recorder, db)
	want := []string{
		`webhook event payout.broadcast (key check:extra) breaks api/fiatless-v1-webhooks.yaml: $.data: additionalProperties: unexpected property "broadcast_attempt_id"`,
		`webhook event transaction.confirmed (key check:missing) breaks api/fiatless-v1-webhooks.yaml: $.data: required: missing property "canonicality_generation"`,
		`webhook event transaction.reverted (key check:mistyped) breaks api/fiatless-v1-webhooks.yaml: $.data.canonicality_generation: type: "2" is not integer`,
		`webhook event payout.queued (key check:renamed) breaks api/fiatless-v1-webhooks.yaml: $.data: required: missing property "asset_id"`,
		`webhook event payout.queued (key check:renamed) breaks api/fiatless-v1-webhooks.yaml: $.data: additionalProperties: unexpected property "chain_asset_id"`,
		`webhook event payout.reorg_detected (key check:amountless) breaks api/fiatless-v1-webhooks.yaml: $.data: required: missing property "amount"`,
		`webhook event wallet.deposit_credited (key check:aggregate) breaks api/fiatless-v1-webhooks.yaml: $.aggregate_type: const: "withdrawal" is not "deposit_wallet"`,
	}
	sort.Strings(want)
	got := append([]string(nil), recorder.errors...)
	sort.Strings(got)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("the check reported:\n%s\nwant exactly:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestTheCheckSkipsWhatNoMerchantReceives(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	insertOutboxEvent(t, db, "history_job:treasury", "wallet.history_sync.queued", "main_wallet", `{"anything": 1}`)
	insertOutboxEvent(t, db, "sweep-reorg:case", "sweep.reorg_detected", "evm_sweep_leg_execution", `{"anything": 1}`)
	insertOutboxEvent(t, db, "test:fake", "deposit.confirmed", "withdrawal", `{"anything": 1}`)
	insertOutboxEvent(t, db, "fixture:fake", "conflicting.event", "withdrawal", `{"fixture": true, "anything": 1}`)

	recorder := &recordingTB{TB: t}
	testutil.CheckWebhookEvents(recorder, db)
	if len(recorder.errors) != 0 {
		t.Fatalf("the check refused events no merchant receives: %q", recorder.errors)
	}
}

// The lines Check 1 recorded into dir, sorted.
func readObserved(t *testing.T, dir string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "observed-*.txt"))
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, name := range files {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.SplitSeq(string(data), "\n") {
			if line != "" {
				lines = append(lines, line)
			}
		}
	}
	sort.Strings(lines)
	return lines
}

// Check 2 counts what writers emitted; this package has no writer, so a run of it alone records nothing.
func TestTheChecksOwnExamplesNeverCountAsEmitted(t *testing.T) {
	testutil.NeedsPostgres(t)
	dir := t.TempDir()
	// Not this test, not the directory's reader, and not the test that records into its own directory.
	command := exec.Command(os.Args[0], "-test.count=1", "-test.skip=^(TestTheChecksOwnExamplesNeverCountAsEmitted|"+
		"TestEveryDocumentedWebhookWasEmitted|TestOnlyAWritersValidEventCountsAsEmitted)$")
	command.Env = append(os.Environ(), testutil.WebhookObservedEnv+"="+dir)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("run this package into a fresh %s: %v\n%s", testutil.WebhookObservedEnv, err, output)
	}
	if recorded := readObserved(t, dir); len(recorded) != 0 {
		t.Fatalf("a run of this package alone counted as emitted:\n%s", strings.Join(recorded, "\n"))
	}
}

func TestOnlyAWritersValidEventCountsAsEmitted(t *testing.T) {
	catalog := loadCatalog(t)
	db := testutil.NewPostgresDB(t)
	valid := exampleData(t, catalog, "payout.confirmed")
	broken := exampleData(t, catalog, "payout.broadcast")
	broken["broadcast_attempt_id"] = uuid.NewString()
	removeAfterTest(t, db,
		insertOutboxEvent(t, db, "writer:valid", "payout.confirmed", "withdrawal", encode(t, valid)),
		insertOutboxEvent(t, db, "writer:broken", "payout.broadcast", "withdrawal", encode(t, broken)),
		insertOutboxEvent(t, db, "check:valid", "transaction.confirmed", "chain_transaction",
			encode(t, exampleData(t, catalog, "transaction.confirmed"))),
	)
	dir := t.TempDir()
	t.Setenv(testutil.WebhookObservedEnv, dir)

	recorder := &recordingTB{TB: t}
	testutil.CheckWebhookEvents(recorder, db)
	if len(recorder.errors) != 1 || !strings.Contains(recorder.errors[0], "(key writer:broken)") {
		t.Fatalf("the check reported %q, want one error for writer:broken", recorder.errors)
	}
	want := []string{"payout.confirmed"}
	for _, path := range testutil.WebhookDataPaths("", valid) {
		want = append(want, "payout.confirmed "+path)
	}
	sort.Strings(want)
	if got := readObserved(t, dir); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("recorded:\n%s\nwant only the writer's valid event:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// Per directory: lines one directory already holds still reach another.
	second := t.TempDir()
	t.Setenv(testutil.WebhookObservedEnv, second)
	testutil.CheckWebhookEvents(&recordingTB{TB: t}, db)
	if got := readObserved(t, second); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("a second directory recorded:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestCoverageGapsNameWhatNoTestEmitted(t *testing.T) {
	catalog := loadCatalog(t)
	observed := map[string]bool{}
	for _, eventType := range catalogEventTypes(catalog) {
		observed[eventType] = true
		_, schema, err := eventDataSchema(catalog, eventType)
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range documentedDataPaths(catalog, schema, "") {
			observed[eventType+" "+path] = true
		}
	}
	if gaps, err := webhookCoverageGaps(catalog, observed); err != nil || len(gaps) != 0 {
		t.Fatalf("full coverage reported gaps %q (err %v)", gaps, err)
	}

	delete(observed, "payout.reorg_resolved")
	for line := range observed {
		if strings.HasSuffix(line, " amounts[].asset_id") && family(line) == "transaction" {
			delete(observed, line)
		}
	}
	gaps, err := webhookCoverageGaps(catalog, observed)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"no test emitted payout.reorg_resolved",
		"no test emitted transaction.* data property amounts[].asset_id",
	}
	if strings.Join(gaps, "\n") != strings.Join(want, "\n") {
		t.Fatalf("gaps = %q, want %q", gaps, want)
	}
}
