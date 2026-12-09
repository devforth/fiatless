package publicapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// One door through HTTP: its answer, a refusal as 409 with its code, a request without the console's row as 400 and an
// unknown record as 404; the other doors share the mapping.
func TestTheConsoleDoorsAnswerOverHTTP(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	handler := NewConsoleDoorsHandler(db)
	call := func(door apiHandler, method, path, body string) *httptest.ResponseRecorder {
		request := jsonRequest(method, path, body, false)
		request.SetPathValue("network_id", uuid.NewString())
		return execute(t, door, withPublicAPIPrincipal(t, request))
	}
	held := func(event uuid.UUID) string {
		return `{"held":true,"reason":"a backup","console_audit_event_id":"` + event.String() + `"}`
	}
	row := func() uuid.UUID {
		return testutil.ConsoleAuditEvent(t, db, "admin_console.payouts.hold", "payout_sends", "every network",
			map[string]any{"held": true, "reason": "a backup"})
	}

	read := call(handler.PayoutSends, http.MethodGet, "/api/v1/admin/payout-sends", "")
	if read.Code != http.StatusOK || read.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("read = %d %s", read.Code, read.Body)
	}
	// No console row, no answer, a field the door does not take, and a console row that does not exist.
	for _, body := range []string{
		`{"held":true,"reason":"a backup"}`,
		`{"reason":"a backup","console_audit_event_id":"` + uuid.NewString() + `"}`,
		`{"held":true,"reason":"a backup","by":"x","console_audit_event_id":"` + uuid.NewString() + `"}`,
		held(uuid.New()),
	} {
		assertCodedError(t, call(handler.SetPayoutSends, http.MethodPost, "/api/v1/admin/payout-sends", body),
			http.StatusBadRequest, "invalid_request", "public-api-test")
	}

	set := call(handler.SetPayoutSends, http.MethodPost, "/api/v1/admin/payout-sends", held(row()))
	var answer struct {
		Held   bool   `json:"held"`
		Reason string `json:"reason"`
		By     string `json:"by"`
	}
	if err := json.Unmarshal(set.Body.Bytes(), &answer); set.Code != http.StatusOK || err != nil || !answer.Held ||
		answer.Reason != "a backup" || answer.By != "owner@example.test" {
		t.Fatalf("hold = %d %s (%v)", set.Code, set.Body, err)
	}
	assertCodedError(t, call(handler.SetPayoutSends, http.MethodPost, "/api/v1/admin/payout-sends", held(row())),
		http.StatusConflict, "payout_sends_already_held", "public-api-test")
	assertCodedError(t, call(handler.ClearHalt, http.MethodPost, "/api/v1/admin/networks/x/clear-halt",
		`{"reason":"the node is fixed","console_audit_event_id":"`+uuid.NewString()+`"}`),
		http.StatusNotFound, "resource_not_found", "public-api-test")
}
