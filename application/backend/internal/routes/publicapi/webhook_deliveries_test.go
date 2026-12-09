package publicapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/repositories"

	"github.com/google/uuid"
)

func TestPublicAPIWebhookDeliveryInspectionExposesEvidenceNotPayloads(t *testing.T) {
	deliveryID := uuid.MustParse("20000000-0000-0000-0000-000000000002")
	endpointID := uuid.MustParse("30000000-0000-0000-0000-000000000003")
	eventID := uuid.MustParse("40000000-0000-0000-0000-000000000004")
	now := time.Date(2026, time.July, 27, 9, 0, 0, 0, time.UTC)
	statusCode := 503
	errorCode := "endpoint_rejected"

	store := &fakePublicAPIStore{webhookDeliveries: []repositories.WebhookDeliveryRecord{{
		ID: deliveryID, EndpointID: endpointID, EventID: eventID,
		EventType: "payout.confirmed", Status: "failed",
		AttemptCount:   12,
		LastStatusCode: &statusCode, LastErrorCode: &errorCode,
		LastAttemptAt: &now, CompletedAt: &now,
		OccurredAt: now, CreatedAt: now, UpdatedAt: now,
	}}}

	request := httptest.NewRequest(http.MethodGet,
		"/api/v1/webhook-deliveries?status=failed&endpoint_id="+endpointID.String(), nil)
	response := execute(t, newTestHandler(store).ListWebhookDeliveries,
		withPublicAPIPrincipal(t, request))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if store.deliveryQuery.Status != "failed" || store.deliveryQuery.EndpointID == nil ||
		*store.deliveryQuery.EndpointID != endpointID {
		t.Fatalf("store query = %#v, want the requested filters", store.deliveryQuery)
	}

	document := decodeJSONDocument(t, response)
	rows, ok := document["data"].([]any)
	if !ok || len(rows) != 1 {
		t.Fatalf("delivery page = %#v", document["data"])
	}
	row := rows[0].(map[string]any)
	event, _ := row["event"].(map[string]any)
	if row["id"] != deliveryID.String() || row["status"] != "failed" ||
		event["id"] != eventID.String() || event["type"] != "payout.confirmed" || event["data"] != nil ||
		fmt.Sprint(row["last_status_code"]) != "503" ||
		row["last_error_code"] != "endpoint_rejected" ||
		fmt.Sprint(row["attempt_count"]) != "12" || row["completed_at"] == nil ||
		row["replayed_from_delivery_id"] != nil {
		t.Fatalf("delivery evidence = %#v", row)
	}
	for _, forbidden := range []string{"secret", "signature", "payload", "url", "response_body", "max_attempts",
		"replay_generation", "delivered_at", "terminal_at", "event_id", "event_type"} {
		if _, exposed := row[forbidden]; exposed {
			t.Fatalf("delivery exposed %q: %#v", forbidden, row)
		}
	}
}

func TestPublicAPIWebhookReplayIsIdempotentAndAttributed(t *testing.T) {
	deadLetterID := uuid.MustParse("20000000-0000-0000-0000-000000000002")
	replayID := uuid.MustParse("50000000-0000-0000-0000-000000000005")
	now := time.Date(2026, time.July, 27, 9, 0, 0, 0, time.UTC)

	store := &fakePublicAPIStore{webhookDelivery: repositories.WebhookDeliveryRecord{
		ID: replayID, EndpointID: uuid.New(), EventID: uuid.New(),
		EventType: "payout.confirmed", Status: "pending",
		AttemptCount: 0, ReplayedFromDeliveryID: &deadLetterID,
		OccurredAt: now, CreatedAt: now, UpdatedAt: now,
	}}

	// 201 when this call made the replay, 200 when an earlier one did, as registerWebhookEndpoint answers.
	for attempt, created := range []bool{true, false} {
		store.replayCreated = created
		request := pathRequest(http.MethodPost,
			"/api/v1/webhook-deliveries/"+deadLetterID.String()+"/replay", deadLetterID)
		response := execute(t, newTestHandler(store).ReplayWebhookDelivery,
			withPublicAPIPrincipal(t, request))
		if want := map[bool]int{true: http.StatusCreated, false: http.StatusOK}[created]; response.Code != want {
			t.Fatalf("replay %d status=%d body=%s, want %d", attempt, response.Code, response.Body.String(), want)
		}
		assertMatchesSpec(t, "replayWebhookDelivery", response.Code, response.Body.Bytes())
		document := decodeJSONDocument(t, response)
		if document["id"] != replayID.String() ||
			document["replayed_from_delivery_id"] != deadLetterID.String() {
			t.Fatalf("replay %d body = %#v", attempt, document)
		}
	}
	if len(store.replayRequestedBy) != 2 {
		t.Fatalf("store saw %d replays, want 2", len(store.replayRequestedBy))
	}
	for _, requestedBy := range store.replayRequestedBy {
		if requestedBy != "public-api-test-key" {
			t.Fatalf("replay attributed to %q, want the authenticated key", requestedBy)
		}
	}
}

// No mode delivers nothing: without a key that signs, no handler is built to register an endpoint.
func TestNoHandlerIsBuiltWithoutASigningKey(t *testing.T) {
	for _, key := range []string{"", "c2hvcnQ"} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("a handler was built with the signing key %q", key)
				}
			}()
			NewHandler(&fakePublicAPIStore{}, config.WebhookConfig{SigningKey: key})
		}()
	}
}
