package publicapi

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/repositories"

	"github.com/google/uuid"
)

func heldPaymentDecision(id uuid.UUID, body string) *http.Request {
	request := jsonRequest(http.MethodPost, "/api/v1/held-payments/"+id.String()+"/decision", body)
	request.SetPathValue("id", id.String())
	return request
}

// release is the one answer there is: any other is refused before the store is asked. An unknown id is a 404, and a
// payment a reorg took a 409 with its own code.
func TestAHeldPaymentTakesOnlyARelease(t *testing.T) {
	store := &fakePublicAPIStore{}
	for _, body := range []string{`{}`, `{"decision":""}`, `{"decision":"send"}`, `{"decision":"RELEASE"}`} {
		response := execute(t, newTestHandler(store).DecideHeldPayment,
			withPublicAPIPrincipal(t, heldPaymentDecision(uuid.New(), body)))
		assertFieldError(t, "decideHeldPayment", response, http.StatusBadRequest, "invalid_request", "decision")
	}
	sent := `{"decision":"release","destination":{"address":"x"}}`
	response := execute(t, newTestHandler(store).DecideHeldPayment,
		withPublicAPIPrincipal(t, heldPaymentDecision(uuid.New(), sent)))
	assertCodedError(t, response, http.StatusBadRequest, "invalid_request", "public-api-test")
	if len(store.calls) != 0 {
		t.Fatalf("a refused answer reached the store: %v", store.calls)
	}

	unknown := &fakePublicAPIStore{err: fmt.Errorf("release: %w", repositories.ErrExternalAPINotFound)}
	response = execute(t, newTestHandler(unknown).DecideHeldPayment,
		withPublicAPIPrincipal(t, heldPaymentDecision(uuid.New(), `{"decision":"release"}`)))
	assertMatchesSpec(t, "decideHeldPayment", http.StatusNotFound, response.Body.Bytes())
	assertCodedError(t, response, http.StatusNotFound, "resource_not_found", "public-api-test")

	reverted := &fakePublicAPIStore{err: fmt.Errorf("release: %w",
		&repositories.ConflictError{Code: "payment_not_confirmed", Message: "a reorg took it"})}
	response = execute(t, newTestHandler(reverted).DecideHeldPayment,
		withPublicAPIPrincipal(t, heldPaymentDecision(uuid.New(), `{"decision":"release"}`)))
	assertMatchesSpec(t, "decideHeldPayment", http.StatusConflict, response.Body.Bytes())
	assertCodedError(t, response, http.StatusConflict, "payment_not_confirmed", "public-api-test")
	if len(reverted.releasedBy) != 1 || reverted.releasedBy[0] != "public-api-test-key" {
		t.Fatalf("the store was told %q released it, want the calling key", reverted.releasedBy)
	}
}
