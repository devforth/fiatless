package schemarules

import (
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm/clause"
)

func TestOutboxDedupAndAuditAppendOnly(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	now := time.Now().UTC()
	event := models.OutboxEvent{
		ID:               uuid.New(),
		DeduplicationKey: "wallet.created:" + uuid.NewString(), EventType: "wallet.created",
		AggregateType: "wallet", AggregateID: uuid.NewString(),
		Payload:    datatypes.JSON([]byte(`{"amount":"100000000000000000000.000001","status":"pending"}`)),
		OccurredAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&event).Error; err != nil {
		t.Fatalf("create outbox event: %v", err)
	}

	duplicate := event
	duplicate.ID = uuid.New()
	duplicate.CreatedAt = time.Time{}
	if err := db.Omit(clause.Associations).Create(&duplicate).Error; err == nil {
		t.Fatal("duplicate outbox deduplication key unexpectedly succeeded")
	}

	invalidPayload := event
	invalidPayload.ID = uuid.New()
	invalidPayload.DeduplicationKey = "invalid-payload:" + uuid.NewString()
	invalidPayload.Payload = datatypes.JSON([]byte(`[]`))
	invalidPayload.CreatedAt = time.Time{}
	if err := db.Omit(clause.Associations).Create(&invalidPayload).Error; err == nil {
		t.Fatal("outbox event with non-object payload unexpectedly succeeded")
	}

	publishedAt := time.Now().UTC()
	if err := db.Model(&models.OutboxEvent{}).Where("id = ?", event.ID).Updates(map[string]any{
		"published_at": publishedAt,
	}).Error; err != nil {
		t.Fatalf("publish outbox event: %v", err)
	}
	if err := db.Model(&models.OutboxEvent{}).Where("id = ?", event.ID).
		Update("payload", datatypes.JSON([]byte(`{"status":"changed"}`))).Error; err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("published outbox mutation error = %v, want immutable trigger error", err)
	}

	requestID := uuid.NewString()
	audit := models.AuditEvent{
		ID:        uuid.New(),
		ActorType: models.AuditActorTypeAdminUser, ActorID: uuid.NewString(),
		Action: "wallet.create", TargetType: "wallet", TargetID: event.AggregateID,
		RequestID: &requestID, SourceIP: new("192.0.2.10"),
		BeforeState: datatypes.JSON([]byte(`{}`)), AfterState: datatypes.JSON([]byte(`{"status":"pending"}`)),
		Metadata: datatypes.JSON([]byte(`{"safe":true}`)), OccurredAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&audit).Error; err != nil {
		t.Fatalf("create audit event: %v", err)
	}
	if err := db.Model(&models.AuditEvent{}).Where("id = ?", audit.ID).
		Update("metadata", datatypes.JSON([]byte(`{"safe":false}`))).Error; err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("audit update error = %v, want append-only trigger error", err)
	}
	if err := db.Where("id = ?", audit.ID).Delete(&models.AuditEvent{}).Error; err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("audit delete error = %v, want append-only trigger error", err)
	}
}
