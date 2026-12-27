package publicapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/rates"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A price source's switch is a person's: no row, a row of the other switch, of another pair or already used is a 400 that
// changes nothing; the console's own row names the person in the audit event, and the pair keeps the key that called.
func TestThePriceSourceSwitchTakesThePersonFromTheConsolesRow(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol, rate_sources)
		VALUES (gen_random_uuid(), 'btcx', 'Bitcoin X', 'BTCX', '{"kraken":"XXBTZUSD","bitstamp":"btcusd"}')`)
	store, err := rates.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	row := func(pair string, enabled bool) string {
		return testutil.ConsoleAuditEvent(t, db, "admin_console.rate_sources.configure", "rate_source", pair,
			map[string]any{"enabled": enabled, "reason": "stale venue"}).String()
	}
	body := func(event string) string {
		return `{"code":"btcx","provider":"bitstamp","enabled":false,"reason":"stale venue","console_audit_event_id":"` +
			event + `"}`
	}
	for name, event := range map[string]string{
		"no row":             "00000000-0000-0000-0000-000000000000",
		"a row not there":    uuid.NewString(),
		"the other switch":   row("btcx:bitstamp", true),
		"another pair's row": row("btcx:kraken", false),
		"another door's row": testutil.ConsoleAuditEvent(t, db, "admin_console.coins.price_sources", "rate_source", "btcx:bitstamp", map[string]any{"enabled": false, "reason": "stale venue"}).String(),
	} {
		assertCodedError(t, postRateSource(t, store, body(event)), http.StatusBadRequest, "invalid_request",
			"public-api-test")
		var states int64
		if err := db.Raw(`SELECT count(*) FROM market_rate_source_states`).Scan(&states).Error; err != nil || states != 0 {
			t.Fatalf("%s changed a switch: %d rows (%v)", name, states, err)
		}
	}
	used := body(row("BTCX:bitstamp", false))
	if response := postRateSource(t, store, used); response.Code != http.StatusOK {
		t.Fatalf("the console's own row = %d %s", response.Code, response.Body)
	}
	assertCodedError(t, postRateSource(t, store, used), http.StatusBadRequest, "invalid_request", "public-api-test")
	var audit struct{ ActorID, Key, Event, By string }
	if err := db.Raw(`
		SELECT audit.actor_id, audit.metadata->>'api_key' AS key, audit.metadata->>'console_audit_event_id' AS event,
		       state.changed_by AS by
		  FROM audit_events AS audit, market_rate_source_states AS state
		 WHERE audit.action = 'rate_source.configure' AND state.provider = 'bitstamp' AND NOT state.enabled`).
		Scan(&audit).Error; err != nil {
		t.Fatal(err)
	}
	if audit.ActorID != "owner@example.test" || audit.Key != "operator:public-api-test-key" ||
		!strings.Contains(used, audit.Event) || audit.Event == "" || audit.By != "operator:public-api-test-key" {
		t.Fatalf("the switch's audit and state = %+v", audit)
	}
}

// One door through HTTP: its answer, a refusal as 409 with its code, a request without the console's row as 400 and an
// unknown record as 404; the other doors share the mapping.
func TestTheConsoleDoorsAnswerOverHTTP(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	handler := NewConsoleDoorsHandler(db)
	call := func(door apiHandler, method, path, body string) *httptest.ResponseRecorder {
		request := jsonRequest(method, path, body)
		request.SetPathValue("network_id", uuid.NewString())
		request.SetPathValue("id", uuid.NewString())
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
	assertCodedError(t, call(handler.SkipUnreadable, http.MethodPost, "/api/v1/admin/networks/x/skip-unreadable",
		`{"block_hash":"b","tx_hash":"t","nothing_left_own_addresses":true,"reason":"a stranger's",
			"console_audit_event_id":"`+uuid.NewString()+`"}`),
		http.StatusNotFound, "resource_not_found", "public-api-test")
	assertCodedError(t, call(handler.ResumeHistory, http.MethodPost, "/api/v1/admin/wallets/x/resume-history",
		`{"reason":"the node is fixed","console_audit_event_id":"`+uuid.NewString()+`"}`),
		http.StatusNotFound, "resource_not_found", "public-api-test")
	assertCodedError(t, call(handler.RaiseDepositIndex, http.MethodPost, "/api/v1/admin/networks/x/deposit-index",
		`{"index":7,"reason":"the old log","console_audit_event_id":"`+uuid.NewString()+`"}`),
		http.StatusBadRequest, "invalid_request", "public-api-test")
	assertCodedError(t, call(handler.SkipUnreadable, http.MethodPost, "/api/v1/admin/networks/x/skip-unreadable",
		`{"block_hash":"b","tx_hash":"t","reason":"a stranger's","console_audit_event_id":"`+uuid.NewString()+`"}`),
		http.StatusBadRequest, "invalid_request", "public-api-test")

	// These two judge the console's row before the record: its refusal shows that every field reached the door.
	target, credit := uuid.NewString(), uuid.NewString()
	of := func(door apiHandler, body string) *httptest.ResponseRecorder {
		request := jsonRequest(http.MethodPost, "/api/v1/admin/x/"+target, body)
		request.SetPathValue("id", target)
		return execute(t, door, withPublicAPIPrincipal(t, request))
	}
	fill := testutil.ConsoleAuditEvent(t, db, "admin_console.withdrawals.fill_nonce_gap", "withdrawal", target,
		map[string]any{"nonce": "7", "reason": "nothing took it"})
	assertCodedError(t, of(handler.FillNonceGap,
		`{"nonce":"7","reason":"nothing took it","console_audit_event_id":"`+fill.String()+`"}`),
		http.StatusConflict, "payout_not_waiting_on_its_nonce", "public-api-test")
	reversal := testutil.ConsoleAuditEvent(t, db, "admin_console.deposit_gaps.reverse_credit", "deposit_gap_incident",
		target, map[string]any{"credit_id": credit, "expected_excess": "0.5", "reason": "recorded since"})
	assertCodedError(t, of(handler.ReverseGapCredit, `{"credit_id":"`+credit+`","expected_excess":"0.5",
		"reason":"recorded since","console_audit_event_id":"`+reversal.String()+`"}`),
		http.StatusNotFound, "resource_not_found", "public-api-test")
}
