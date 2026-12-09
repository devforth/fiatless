package schemarules

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm/clause"
)

func durablePtr[T any](value T) *T {
	return &value
}

func TestIdempotencyClaimConstraints(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	now := time.Now().UTC()
	claim := models.IdempotencyKey{
		ID:  uuid.New(),
		Key: "wallet-create-42", Operation: "POST /api/v1/wallets",
		RequestHash: bytes.Repeat([]byte{0x12}, 32), ExpiresAt: now.Add(24 * time.Hour),
	}
	if err := db.Omit(clause.Associations).Create(&claim).Error; err != nil {
		t.Fatalf("create idempotency claim: %v", err)
	}

	duplicate := claim
	duplicate.ID = uuid.New()
	duplicate.RequestHash = bytes.Repeat([]byte{0x13}, 32)
	duplicate.CreatedAt = time.Time{}
	if err := db.Omit(clause.Associations).Create(&duplicate).Error; err == nil ||
		!strings.Contains(err.Error(), "uq_idempotency_keys_key") {
		t.Fatalf("duplicate idempotency key error = %v, want uq_idempotency_keys_key", err)
	}
	// Another call's key of the same text is another key.
	otherCall := duplicate
	otherCall.ID = uuid.New()
	otherCall.Operation = "POST /api/v1/withdrawals"
	if err := db.Omit(clause.Associations).Create(&otherCall).Error; err != nil {
		t.Fatalf("the same key text for another call was refused: %v", err)
	}

	// A response is whole and a success, or there is none: a status without its body, or an error status, is refused.
	for name, partial := range map[string]models.IdempotencyKey{
		"a status without a body": {ResponseStatus: durablePtr(202), ResponseHeaders: datatypes.JSON([]byte(`{}`))},
		"an error status": {ResponseStatus: durablePtr(500), ResponseHeaders: datatypes.JSON([]byte(`{}`)),
			ResponseBody: datatypes.JSON([]byte(`{"error":"unexpected"}`))},
	} {
		partial.ID, partial.Key, partial.Operation = uuid.New(), "partial-response", "POST /api/v1/wallets"
		partial.RequestHash, partial.ExpiresAt = bytes.Repeat([]byte{0x14}, 32), now.Add(time.Hour)
		if err := db.Omit(clause.Associations).Create(&partial).Error; err == nil ||
			!strings.Contains(err.Error(), "ck_idempotency_keys_state") {
			t.Fatalf("a claim with %s = %v, want ck_idempotency_keys_state", name, err)
		}
	}

	resourceID := uuid.New()
	if err := db.Model(&models.IdempotencyKey{}).Where("id = ?", claim.ID).Updates(map[string]any{
		"resource_id":      resourceID,
		"response_status":  201,
		"response_headers": datatypes.JSON([]byte(`{"content-type":"application/json"}`)),
		"response_body":    datatypes.JSON([]byte(`{"amount":"1.250000","id":"` + resourceID.String() + `"}`)),
	}).Error; err != nil {
		t.Fatalf("complete idempotency claim: %v", err)
	}

	if err := db.Model(&models.IdempotencyKey{}).Where("id = ?", claim.ID).
		Update("response_body", datatypes.JSON([]byte(`{"id":"changed"}`))).Error; err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("terminal response mutation error = %v, want immutable trigger error", err)
	}
}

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
		RequestID: &requestID, SourceIP: durablePtr("192.0.2.10"),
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
