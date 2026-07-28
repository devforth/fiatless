package publicapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"fiatless/internal/config"
	"fiatless/internal/repositories"

	"github.com/google/uuid"
)

// TestPublicAPIWebhookDeliveryInspectionExposesEvidenceNotPayloads.
//
// The dead-letter view is the only way an integrator can tell "never
// dispatched" from "dispatched and refused", so it has to carry the attempt
// evidence — and only the evidence. The endpoint's own response body is never
// stored, and nothing here may leak a signing secret.
func TestPublicAPIWebhookDeliveryInspectionExposesEvidenceNotPayloads(t *testing.T) {
	projectID := uuid.MustParse("10000000-0000-0000-0000-000000000001")
	deliveryID := uuid.MustParse("20000000-0000-0000-0000-000000000002")
	endpointID := uuid.MustParse("30000000-0000-0000-0000-000000000003")
	eventID := uuid.MustParse("40000000-0000-0000-0000-000000000004")
	now := time.Date(2026, time.July, 27, 9, 0, 0, 0, time.UTC)
	statusCode := 503
	errorCode := "endpoint_rejected"

	store := &fakePublicAPIStore{webhookDeliveries: []repositories.WebhookDeliveryRecord{{
		ID: deliveryID, EndpointID: endpointID, EventID: eventID,
		EventType: "withdrawal.confirmed", Status: "failed",
		AttemptCount: 12, MaxAttempts: 12,
		LastStatusCode: &statusCode, LastErrorCode: &errorCode,
		LastAttemptAt: &now, TerminalAt: &now,
		OccurredAt: now, CreatedAt: now, UpdatedAt: now,
	}}}

	request := httptest.NewRequest(http.MethodGet,
		"/api/v1/webhook-deliveries?status=failed&endpoint_id="+endpointID.String(), nil)
	response := execute(t, newTestHandler(store).ListWebhookDeliveries,
		withPublicAPIPrincipal(t, request, projectID))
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
	if row["id"] != deliveryID.String() || row["status"] != "failed" ||
		row["event_type"] != "withdrawal.confirmed" ||
		fmt.Sprint(row["last_status_code"]) != "503" ||
		row["last_error_code"] != "endpoint_rejected" ||
		fmt.Sprint(row["attempt_count"]) != "12" ||
		fmt.Sprint(row["replay_generation"]) != "0" || row["replayed_from_delivery_id"] != nil {
		t.Fatalf("delivery evidence = %#v", row)
	}
	for _, forbidden := range []string{"secret", "signature", "payload", "url", "response_body"} {
		if _, exposed := row[forbidden]; exposed {
			t.Fatalf("delivery exposed %q: %#v", forbidden, row)
		}
	}
}

// TestPublicAPIWebhookReplayIsIdempotentAndAttributed.
//
// Two calls must answer the same delivery. The handler also has to hand the
// store the authenticated key, because a replay is an operator action and the
// database records who asked for it.
func TestPublicAPIWebhookReplayIsIdempotentAndAttributed(t *testing.T) {
	projectID := uuid.MustParse("10000000-0000-0000-0000-000000000001")
	deadLetterID := uuid.MustParse("20000000-0000-0000-0000-000000000002")
	replayID := uuid.MustParse("50000000-0000-0000-0000-000000000005")
	now := time.Date(2026, time.July, 27, 9, 0, 0, 0, time.UTC)

	store := &fakePublicAPIStore{webhookDelivery: repositories.WebhookDeliveryRecord{
		ID: replayID, EndpointID: uuid.New(), EventID: uuid.New(),
		EventType: "withdrawal.confirmed", Status: "pending",
		AttemptCount: 0, MaxAttempts: 12,
		ReplayGeneration: 1, ReplayedFromDeliveryID: &deadLetterID,
		OccurredAt: now, CreatedAt: now, UpdatedAt: now,
	}}

	for attempt, created := range []bool{true, false} {
		store.replayCreated = created
		request := pathRequest(http.MethodPost,
			"/api/v1/webhook-deliveries/"+deadLetterID.String()+"/replay", deadLetterID)
		response := execute(t, newTestHandler(store).ReplayWebhookDelivery,
			withPublicAPIPrincipal(t, request, projectID))
		if response.Code != http.StatusOK {
			t.Fatalf("replay %d status=%d body=%s", attempt, response.Code, response.Body.String())
		}
		document := decodeJSONDocument(t, response)
		if document["id"] != replayID.String() ||
			fmt.Sprint(document["replay_generation"]) != "1" ||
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

// A deployment with no signing key cannot produce a verifiable callback, so it
// must refuse to queue one rather than dispatching an unsignable request.
func TestPublicAPIWebhookReplayRefusesWithoutASigner(t *testing.T) {
	projectID := uuid.New()
	deliveryID := uuid.New()
	store := &fakePublicAPIStore{}
	handler := NewHandler(store, config.APICursorConfig{
		KeyID:   "test-v1",
		HMACKey: "a2tra2tra2tra2tra2tra2tra2tra2tra2tra2tra2s",
		TTL:     15 * time.Minute,
	}, config.WebhookConfig{})

	request := pathRequest(http.MethodPost,
		"/api/v1/webhook-deliveries/"+deliveryID.String()+"/replay", deliveryID)
	response := execute(t, handler.ReplayWebhookDelivery,
		withPublicAPIPrincipal(t, request, projectID))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d, want 503; body=%s", response.Code, response.Body.String())
	}
	if len(store.calls) != 0 {
		t.Fatalf("an unsignable deployment still reached the store: %+v", store.calls)
	}
}
