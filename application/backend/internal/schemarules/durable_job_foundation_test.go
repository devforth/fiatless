package schemarules

import (
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm/clause"
)

func TestTheOutboxTakesAnEventOnceAndAsAnObject(t *testing.T) {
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
}
