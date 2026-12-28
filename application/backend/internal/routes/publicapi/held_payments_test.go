package publicapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/repositories"

	"github.com/google/uuid"
)

func heldPaymentDecision(id uuid.UUID, body string) *http.Request {
	request := jsonRequest(http.MethodPost, "/api/v1/held-payments/"+id.String()+"/decision", body)
	request.SetPathValue("id", id.String())
	return request
}

// The answer is release, or send with a destination; anything else is refused before the store is asked. An unknown id is
// a 404, a payment a reorg took and another standing answer a 409 each with its code, and an address of the install a
// 422 that names the field.
func TestAHeldPaymentTakesAReleaseOrASend(t *testing.T) {
	store := &fakePublicAPIStore{}
	answer := func(store Store, body string) *httptest.ResponseRecorder {
		return execute(t, newTestHandler(store).DecideHeldPayment,
			withPublicAPIPrincipal(t, heldPaymentDecision(uuid.New(), body)))
	}
	for body, field := range map[string]string{
		`{}`:                                     "decision",
		`{"decision":""}`:                        "decision",
		`{"decision":"RELEASE"}`:                 "decision",
		`{"decision":"send"}`:                    "destination",
		`{"decision":"send","destination":null}`: "destination",
		`{"decision":"send","destination":{"address":""}}`:                "destination.address",
		`{"decision":"send","destination":{"address":" x"}}`:              "destination.address",
		`{"decision":"send","destination":{"address":"x","tag":-1}}`:      "destination.tag",
		`{"decision":"release","destination":{"address":"x","tag":null}}`: "destination",
	} {
		assertFieldError(t, "decideHeldPayment", answer(store, body), http.StatusBadRequest, "invalid_request", field)
	}
	if len(store.calls) != 0 {
		t.Fatalf("a refused answer reached the store: %v", store.calls)
	}

	tag := int64(7)
	for body, want := range map[string]*repositories.HeldPaymentDestination{
		`{"decision":"release"}`:                                    nil,
		`{"decision":"send","destination":{"address":"x","tag":7}}`: {Address: "x", Tag: &tag},
	} {
		answered := &fakePublicAPIStore{}
		response := answer(answered, body)
		assertMatchesSpec(t, "decideHeldPayment", http.StatusOK, response.Body.Bytes())
		if response.Code != http.StatusOK || len(answered.answeredTo) != 1 ||
			!reflect.DeepEqual(answered.answeredTo[0], want) || answered.answeredBy[0] != "public-api-test-key" {
			t.Fatalf("%s answered %d and told the store %+v by %q", body, response.Code, answered.answeredTo,
				answered.answeredBy)
		}
	}

	for _, test := range []struct {
		err    error
		status int
		code   string
	}{
		{repositories.ErrExternalAPINotFound, http.StatusNotFound, "resource_not_found"},
		{&repositories.ConflictError{Code: "payment_not_confirmed", Message: "a reorg took it"}, http.StatusConflict,
			"payment_not_confirmed"},
		{&repositories.ConflictError{Code: "resource_conflict", Message: "another answer stands"}, http.StatusConflict,
			"resource_conflict"},
		{repositories.ErrServiceUnavailable, http.StatusServiceUnavailable, "service_unavailable"},
	} {
		response := answer(&fakePublicAPIStore{err: fmt.Errorf("answer: %w", test.err)}, `{"decision":"release"}`)
		assertMatchesSpec(t, "decideHeldPayment", test.status, response.Body.Bytes())
		assertCodedError(t, response, test.status, test.code, "public-api-test")
	}
	assertFieldError(t, "decideHeldPayment", answer(&fakePublicAPIStore{err: fmt.Errorf("answer: %w",
		repositories.ErrOwnDestination)}, `{"decision":"send","destination":{"address":"x","tag":null}}`),
		http.StatusUnprocessableEntity, "destination_not_allowed", "destination.address")
}
