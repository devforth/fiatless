package publicapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ops"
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

// The console's door takes the same answers with the status the person saw, the reason and the console's audit row, and
// gives the store who answers. What the row does not record never reaches it as the shop's own answer.
func TestThePersonsAnswerNeedsTheConsolesRow(t *testing.T) {
	answer := func(store Store, body string) *httptest.ResponseRecorder {
		return execute(t, newTestHandler(store).AnswerHeldPaymentAsOperator,
			withPublicAPIPrincipal(t, heldPaymentDecision(uuid.New(), body)))
	}
	const door = `"status":"waiting","reason":"checked","console_audit_event_id":"7b85986d-43a3-5e36-bdd8-dc7d7d79e19b"`
	store := &fakePublicAPIStore{}
	for body, field := range map[string]string{
		`{"decision":"send",` + door + `}`:                             "destination",
		`{"decision":"release","status":"waiting","reason":"checked"}`: "console_audit_event_id",
	} {
		assertFieldError(t, "answerHeldPayment", answer(store, body), http.StatusBadRequest, "invalid_request", field)
	}
	if response := answer(store, `{"decision":"release","status":"waiting","reason":" ",
		"console_audit_event_id":"7b85986d-43a3-5e36-bdd8-dc7d7d79e19b"}`); response.Code != http.StatusBadRequest {
		t.Fatalf("an answer without a reason = %d %s, want 400", response.Code, response.Body)
	}
	if len(store.calls) != 0 {
		t.Fatalf("a refused answer reached the store: %v", store.calls)
	}
	for body, want := range map[string]*repositories.HeldPaymentDestination{
		`{"decision":"release",` + door + `}`:                                       nil,
		`{"decision":"send","destination":{"address":"x","tag":null},` + door + `}`: {Address: "x"},
	} {
		answered := &fakePublicAPIStore{}
		response := answer(answered, body)
		assertMatchesSpec(t, "answerHeldPayment", http.StatusOK, response.Body.Bytes())
		if response.Code != http.StatusOK || len(answered.answeredTo) != 1 ||
			!reflect.DeepEqual(answered.answeredTo[0], want) || !answered.answeredByAPerson {
			t.Fatalf("%s answered %d and told the store %+v by a person: %t", body, response.Code, answered.answeredTo,
				answered.answeredByAPerson)
		}
	}
	for err, status := range map[error]int{
		repositories.ErrServiceUnavailable: http.StatusServiceUnavailable, ops.ErrInvalidConsoleDoor: http.StatusBadRequest,
		repositories.ErrExternalAPINotFound: http.StatusNotFound, repositories.ErrOwnDestination: http.StatusUnprocessableEntity,
		&repositories.ConflictError{Code: "resource_conflict", Message: "it changed"}: http.StatusConflict,
	} {
		response := answer(&fakePublicAPIStore{err: fmt.Errorf("answer: %w", err)}, `{"decision":"release",`+door+`}`)
		assertMatchesSpec(t, "answerHeldPayment", status, response.Body.Bytes())
		if response.Code != status {
			t.Fatalf("%v answers %d, want %d", err, response.Code, status)
		}
	}
}
