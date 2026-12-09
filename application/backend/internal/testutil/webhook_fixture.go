package testutil

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/webhooks"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type RecordedWebhook struct {
	Body      []byte
	Headers   http.Header
	EventType string
	Attempt   string
}

type WebhookFixture struct {
	DB       *gorm.DB
	Store    *webhooks.Store
	Signer   *webhooks.Signer
	Worker   *webhooks.Worker
	Endpoint WebhookEndpoint
	Server   *httptest.Server

	mu       sync.Mutex
	received []RecordedWebhook
}

func (f *WebhookFixture) record(request *http.Request) {
	body, _ := io.ReadAll(request.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.received = append(f.received, RecordedWebhook{
		Body:      body,
		Headers:   request.Header.Clone(),
		EventType: request.Header.Get("X-Fiatless-Event-Type"),
		Attempt:   request.Header.Get("X-Fiatless-Attempt"),
	})
}

func (f *WebhookFixture) Deliveries() []RecordedWebhook {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]RecordedWebhook(nil), f.received...)
}

func NewWebhookFixture(t *testing.T, status func() int) *WebhookFixture {
	t.Helper()
	db := NewPostgresDB(t)
	fixture := &WebhookFixture{DB: db}

	fixture.Server = httptest.NewTLSServer(http.HandlerFunc(
		func(writer http.ResponseWriter, request *http.Request) {
			fixture.record(request)
			writer.WriteHeader(status())
		},
	))
	t.Cleanup(fixture.Server.Close)

	endpoint := WebhookEndpoint{
		ID:  uuid.New(),
		URL: fixture.Server.URL, SecretVersion: 1,
		Status: models.WebhookEndpointStatusActive,
	}
	if err := db.Omit(clause.Associations).Create(&endpoint).Error; err != nil {
		t.Fatalf("register webhook endpoint: %v", err)
	}
	fixture.Endpoint = endpoint

	store, err := webhooks.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := webhooks.NewSigner(bytes.Repeat([]byte("s"), 32))
	if err != nil {
		t.Fatal(err)
	}
	worker, err := webhooks.NewWorker(store, signer, fixture.Server.Client(),
		webhooks.WorkerConfig{
			LeaseDuration: time.Minute, RequestTimeout: 5 * time.Second,
		})
	if err != nil {
		t.Fatal(err)
	}
	fixture.Store, fixture.Signer, fixture.Worker = store, signer, worker
	return fixture
}

func (f *WebhookFixture) EmitEvent(t *testing.T, eventType string, payload string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if err := f.DB.Exec(`
		INSERT INTO outbox_events (
			id, deduplication_key, event_type, aggregate_type,
			aggregate_id, payload, occurred_at,
			created_at
		) VALUES (?, ?, ?, 'withdrawal', ?, ?::jsonb, now(), now())
	`, id, "test:"+id.String(), eventType,
		id.String(), payload).Error; err != nil {
		t.Fatalf("emit outbox event: %v", err)
	}
	return id
}

func WebhookScalar(t *testing.T, db *gorm.DB, query string, args ...any) int64 {
	t.Helper()
	var count int64
	if err := db.Raw(query, args...).Scan(&count).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	return count
}

type WebhookEndpoint struct {
	ID            uuid.UUID                    `gorm:"type:uuid;primaryKey"`
	URL           string                       `gorm:"column:url;not null"`
	Description   *string                      ``
	SecretVersion int                          `gorm:"not null;default:1"`
	Status        models.WebhookEndpointStatus `gorm:"type:text;not null;default:active"`
	CreatedAt     time.Time                    ``
	UpdatedAt     time.Time                    ``
}

func (WebhookEndpoint) TableName() string { return "webhook_endpoints" }
