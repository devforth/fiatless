package repositories_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/apiauth"
	"github.com/devforth/fiatless/application/backend/internal/reqctx"
	"github.com/devforth/fiatless/application/backend/internal/routes"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// One API call as the key keyID, holding webhooks:manage only.
func webhookCallAs(t *testing.T, router *routes.Router, keyID, method, target, body string) (int, map[string]any) {
	t.Helper()
	digest := sha256.Sum256([]byte(keyID + "-secret"))
	verifier, err := apiauth.NewVerifier(fmt.Sprintf(`[{"id":%q,"sha256":%q,"scopes":["webhooks:manage"]}]`,
		keyID, hex.EncodeToString(digest[:])))
	if err != nil {
		t.Fatal(err)
	}
	principal, ok := verifier.Authenticate(keyID + "-secret")
	if !ok {
		t.Fatal("authenticate")
	}
	request := httptest.NewRequest(method, target, strings.NewReader(body))
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	request = request.WithContext(reqctx.WithRequestID(apiauth.WithPrincipal(request.Context(), principal), "key-test"))
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	document := map[string]any{}
	if response.Body.Len() > 0 {
		if err := json.NewDecoder(response.Body).Decode(&document); err != nil {
			t.Fatalf("decode %s %s: %v", method, target, err)
		}
	}
	return response.Code, document
}

// Round 29 SA-02 and SA-03: registering a URL again gave any manage key the live secret, unrecorded, and a
// rotation or a disable named no key. Run as the runtime role, so the audit rows need only its grants.
func TestARegistrationAgainReturnsNoSecretAndEachChangeNamesItsKey(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	router := newWebhookAPIRouter(t, testutil.RuntimeRoleDB(t, db), webhookAPISigningKey)
	const url = "https://merchant.example.com/hooks/fiatless"

	status, created := webhookCallAs(t, router, "integrator", http.MethodPost, "/api/v1/webhook-endpoints",
		`{"url":"`+url+`"}`)
	if status != http.StatusCreated || !strings.HasPrefix(fmt.Sprint(created["secret"]), "whsec_") {
		t.Fatalf("premise: register = %d %v", status, created)
	}
	id := created["id"].(string)

	status, again := webhookCallAs(t, router, "leaked-monitoring-key", http.MethodPost, "/api/v1/webhook-endpoints",
		`{"url":"`+url+`","events":["transaction.confirmed"]}`)
	if status != http.StatusOK || again["id"] != id || fmt.Sprint(again["events"]) != "[transaction.confirmed]" {
		t.Fatalf("re-registration = %d %v", status, again)
	}
	if _, leaked := again["secret"]; leaked {
		t.Fatal("a key that did not create the endpoint read its signing secret by registering its URL again")
	}
	// Nor its creator: only a rotation hands out a secret again. Changing nothing, it records nothing.
	if status, mine := webhookCallAs(t, router, "integrator", http.MethodPost, "/api/v1/webhook-endpoints",
		`{"url":"`+url+`"}`); status != http.StatusOK || mine["secret"] != nil {
		t.Fatalf("the creator's registration again = %d %v", status, mine)
	}
	if status, rotated := webhookCallAs(t, router, "leaked-monitoring-key", http.MethodPost,
		"/api/v1/webhook-endpoints/"+id+"/rotate-secret", ""); status != http.StatusOK || rotated["secret"] == nil {
		t.Fatalf("rotate = %d %v", status, rotated)
	}
	if status, disabled := webhookCallAs(t, router, "leaked-monitoring-key", http.MethodPost,
		"/api/v1/webhook-endpoints/"+id+"/disable", ""); status != http.StatusOK {
		t.Fatalf("disable = %d %v", status, disabled)
	}
	// Disabling again changes nothing, so it records nothing.
	if status, _ := webhookCallAs(t, router, "integrator", http.MethodPost,
		"/api/v1/webhook-endpoints/"+id+"/disable", ""); status != http.StatusOK {
		t.Fatalf("disable again = %d", status)
	}

	var rows []struct {
		ActorType string `gorm:"column:actor_type"`
		ActorID   string `gorm:"column:actor_id"`
		Action    string `gorm:"column:action"`
		Target    string `gorm:"column:target"`
		Before    string `gorm:"column:before_state"`
		After     string `gorm:"column:after_state"`
	}
	if err := db.Raw(`SELECT actor_type, actor_id, action, target_type || ':' || target_id AS target,
	                         coalesce(before_state::text, '') AS before_state, after_state::text AS after_state
	                    FROM audit_events ORDER BY occurred_at, id`).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	want := []string{
		`admin_user operator:integrator webhook_endpoint.register  {"events": null, "status": "active", "secret_version": 1}`,
		`admin_user operator:leaked-monitoring-key webhook_endpoint.update {"events": null} {"events": ["transaction.confirmed"]}`,
		`admin_user operator:leaked-monitoring-key webhook_endpoint.rotate_secret {"secret_version": 1} {"secret_version": 2}`,
		`admin_user operator:leaked-monitoring-key webhook_endpoint.disable {"status": "active"} {"status": "disabled"}`,
	}
	if len(rows) != len(want) {
		t.Fatalf("audit rows = %+v, want %d", rows, len(want))
	}
	for index, row := range rows {
		got := strings.Join([]string{row.ActorType, row.ActorID, row.Action, row.Before, row.After}, " ")
		if got != want[index] || row.Target != "webhook_endpoint:"+id {
			t.Errorf("audit row %d = %q on %s, want %q on webhook_endpoint:%s", index, got, row.Target, want[index], id)
		}
		if strings.Contains(got, "whsec_") {
			t.Errorf("audit row %d holds a secret: %q", index, got)
		}
	}
}
