package testutil

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/sqlfrag"
	"fiatless/internal/webhooks"
)

const (
	WebhookCatalogPath = "api/fiatless-v1-webhooks.yaml"
	// A directory; each test process appends the event types and data paths it validated.
	WebhookObservedEnv = "FIATLESS_WEBHOOK_OBSERVED"
)

var (
	webhookCatalogOnce sync.Once
	webhookCatalog     OpenAPIDocument
	webhookCatalogErr  error

	webhookObservedMu   sync.Mutex
	webhookObservedSeen = map[string]bool{}
)

// An operator's "Block private addresses" turned off with these ranges, so deliveries may reach a local receiver.
func AllowWebhookAddresses(t *testing.T, db *gorm.DB, ranges ...string) {
	t.Helper()
	MustExec(t, db, `INSERT INTO webhook_private_addresses (block_private_addresses, allowlist) VALUES (false, ?::cidr[])
		ON CONFLICT (singleton) DO UPDATE SET block_private_addresses = false, allowlist = EXCLUDED.allowlist`,
		sqlfrag.TextArray(ranges))
}

func WebhookCatalog() (OpenAPIDocument, error) {
	webhookCatalogOnce.Do(func() {
		webhookCatalog, webhookCatalogErr = LoadOpenAPIDocument(WebhookCatalogPath)
	})
	return webhookCatalog, webhookCatalogErr
}

// The request body schema of one documented event type, or nil when the catalog has none.
func (d OpenAPIDocument) WebhookSchema(eventType string) map[string]any {
	node := any(d.Root)
	for _, key := range []string{"webhooks", eventType, "post", "requestBody", "content", "application/json", "schema"} {
		object, ok := node.(map[string]any)
		if !ok {
			return nil
		}
		node = object[key]
	}
	schema, _ := node.(map[string]any)
	return schema
}

// Runs after every DB test: each delivered event a writer left, the test event too, must be exactly what the catalog
// documents. Skipped: aggregates no merchant receives, deduplication keys starting "test:", payloads marked "fixture": true.
func CheckWebhookEvents(tb testing.TB, db *gorm.DB) {
	tb.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	var present bool
	if err := db.WithContext(ctx).Raw(`SELECT to_regclass('public.outbox_events') IS NOT NULL`).
		Scan(&present).Error; err != nil {
		tb.Errorf("webhook catalog check: %v", err)
		return
	}
	if !present {
		return
	}
	var rows []struct {
		ID               uuid.UUID `gorm:"column:id"`
		DeduplicationKey string    `gorm:"column:deduplication_key"`
		EventType        string    `gorm:"column:event_type"`
		AggregateType    string    `gorm:"column:aggregate_type"`
		AggregateID      string    `gorm:"column:aggregate_id"`
		SchemaVersion    int       `gorm:"column:schema_version"`
		OccurredAt       time.Time `gorm:"column:occurred_at"`
		Payload          string    `gorm:"column:payload"`
	}
	if err := db.WithContext(ctx).Raw(`
		SELECT id, deduplication_key, event_type, aggregate_type, aggregate_id,
		       schema_version, occurred_at, payload::text AS payload
		  FROM public.outbox_events
		 ORDER BY created_at, id
	`).Scan(&rows).Error; err != nil {
		tb.Errorf("webhook catalog check: %v", err)
		return
	}
	if len(rows) == 0 {
		return
	}
	catalog, err := WebhookCatalog()
	if err != nil {
		tb.Errorf("webhook catalog check: load %s: %v", WebhookCatalogPath, err)
		return
	}
	for _, row := range rows {
		sent := webhooks.Delivered(row.AggregateType) || row.EventType == webhooks.TestEvent
		if !sent || strings.HasPrefix(row.DeduplicationKey, "test:") {
			continue
		}
		var data map[string]any
		if err := json.Unmarshal([]byte(row.Payload), &data); err == nil && data["fixture"] == true {
			continue
		}
		body, err := webhooks.EnvelopeBody(webhooks.Claim{
			EventID: row.ID, EventType: row.EventType, AggregateType: row.AggregateType,
			AggregateID: row.AggregateID, SchemaVersion: row.SchemaVersion,
			OccurredAt: row.OccurredAt, Payload: []byte(row.Payload),
		})
		var envelope any
		if err == nil {
			err = json.Unmarshal(body, &envelope)
		}
		if err != nil {
			tb.Errorf("webhook event %s (key %s) cannot be sent: %v", row.EventType, row.DeduplicationKey, err)
			continue
		}
		schema := catalog.WebhookSchema(row.EventType)
		if schema == nil {
			tb.Errorf("webhook event %s (key %s) is not in %s; document it or stop delivering it",
				row.EventType, row.DeduplicationKey, WebhookCatalogPath)
			continue
		}
		problems := catalog.Validate(envelope, schema, "$")
		for _, problem := range problems {
			tb.Errorf("webhook event %s (key %s) breaks %s: %s",
				row.EventType, row.DeduplicationKey, WebhookCatalogPath, problem)
		}
		// Check 2 counts what writers emitted: never a refused event, never the checker's own "check:" examples.
		if len(problems) > 0 || strings.HasPrefix(row.DeduplicationKey, "check:") {
			continue
		}
		if err := recordWebhookObserved(row.EventType, data); err != nil {
			tb.Errorf("webhook catalog check: record %s: %v", WebhookObservedEnv, err)
		}
	}
}

// Object keys, with "[]" for array items: amounts[].asset_id.
func WebhookDataPaths(prefix string, value any) []string {
	var paths []string
	switch typed := value.(type) {
	case map[string]any:
		for key, item := range typed {
			path := prefix + key
			paths = append(paths, path)
			paths = append(paths, WebhookDataPaths(path+".", item)...)
		}
	case []any:
		for _, item := range typed {
			paths = append(paths, WebhookDataPaths(strings.TrimSuffix(prefix, ".")+"[].", item)...)
		}
	}
	sort.Strings(paths)
	return paths
}

func recordWebhookObserved(eventType string, data map[string]any) error {
	dir := strings.TrimSpace(os.Getenv(WebhookObservedEnv))
	if dir == "" {
		return nil
	}
	lines := []string{eventType}
	for _, path := range WebhookDataPaths("", data) {
		lines = append(lines, eventType+" "+path)
	}
	webhookObservedMu.Lock()
	defer webhookObservedMu.Unlock()
	var fresh strings.Builder
	for _, line := range lines {
		// Per directory: a test that records into its own leaves the suite's untouched.
		if key := dir + "\n" + line; !webhookObservedSeen[key] {
			webhookObservedSeen[key] = true
			fresh.WriteString(line + "\n")
		}
	}
	if fresh.Len() == 0 {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	file, err := os.OpenFile(filepath.Join(dir, fmt.Sprintf("observed-%d.txt", os.Getpid())),
		os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := file.WriteString(fresh.String()); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}
