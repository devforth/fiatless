package repositories_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/netip"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/routes"
	"github.com/devforth/fiatless/application/backend/internal/routes/publicapi"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/webhooks/destination"
)

const privateAddressesDoor = "/api/v1/admin/webhooks/private-addresses"

// On the runtime role: each change is audited with what it replaced, and registration follows it at once.
func TestThePrivateAddressDoorRecordsEachChangeAndRegistrationFollowsIt(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	runtime := testutil.RuntimeRoleDB(t, db)
	door := routes.NewRouter()
	publicapi.NewWebhookPrivateAddressesHandler(runtime).Register(door)
	hooks := newWebhookAPIRouter(t, runtime, webhookAPISigningKey)
	register := func(url string) int {
		status, _ := webhookCallAs(t, hooks, "integrator", http.MethodPost, "/api/v1/webhook-endpoints",
			`{"url":"`+url+`"}`)
		return status
	}
	set := func(body string) (int, map[string]any) {
		return webhookCallAs(t, door, "console", http.MethodPost, privateAddressesDoor, body)
	}
	seven := destination.PrivateAddresses{Allowlist: destination.DefaultAllowlist}.AllowlistText()

	if status, setting := webhookCallAs(t, door, "console", http.MethodGet, privateAddressesDoor, ""); status !=
		http.StatusOK || setting["block_private_addresses"] != true || !sameList(setting["allowlist"], seven) {
		t.Fatalf("unset = %d %v, want blocked with the seven ranges ready", status, setting)
	}
	for body, field := range map[string]string{
		`{"allowlist":[]}`:                                             "block_private_addresses",
		`{"block_private_addresses":false}`:                            "allowlist",
		`{"block_private_addresses":false,"allowlist":["10.1.2.3/8"]}`: "allowlist",
		`{"block_private_addresses":false,"allowlist":["intranet"]}`:   "allowlist",
	} {
		status, refusal := set(body)
		if detail, _ := refusal["error"].(map[string]any); status != http.StatusBadRequest || detail["field"] != field {
			t.Errorf("%s = %d %v, want 400 naming %s", body, status, refusal, field)
		}
	}
	if register("https://10.0.0.7/hook") != http.StatusBadRequest {
		t.Fatal("a private literal registered while blocked")
	}

	if status, setting := set(`{"block_private_addresses":false,"allowlist":["10.0.0.0/8"]}`); status != http.StatusOK ||
		setting["block_private_addresses"] != false || !sameList(setting["allowlist"], []string{"10.0.0.0/8"}) {
		t.Fatalf("open 10.0.0.0/8 = %d %v", status, setting)
	}
	if register("https://10.0.0.7/hook") != http.StatusCreated || register("https://192.168.0.7/hook") != http.StatusBadRequest {
		t.Fatal("open, registration did not admit exactly 10.0.0.0/8")
	}
	if status, setting := set(`{"block_private_addresses":true,"allowlist":["10.0.0.0/8"]}`); status != http.StatusOK ||
		setting["block_private_addresses"] != true {
		t.Fatalf("block again = %d %v", status, setting)
	}
	if register("https://10.0.0.8/hook") != http.StatusBadRequest {
		t.Fatal("blocked again, a private literal still registered")
	}

	for _, change := range [][2]string{
		{privateAddressesJSON(true, seven...), privateAddressesJSON(false, "10.0.0.0/8")},
		{privateAddressesJSON(false, "10.0.0.0/8"), privateAddressesJSON(true, "10.0.0.0/8")},
	} {
		if countRows(t, db, `SELECT count(*) FROM audit_events WHERE action = 'webhook_private_addresses.configure'
			AND actor_id = 'operator:console' AND before_state = ?::jsonb AND after_state = ?::jsonb`,
			change[0], change[1]) != 1 {
			t.Errorf("no audit row records the change from %s to %s", change[0], change[1])
		}
	}
}

// A second writer waits for the first, so its audit row's before is what the first wrote, never the state both read.
func TestTwoPrivateAddressChangesAuditWhatEachReplaced(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	ctx := context.Background()
	open := destination.PrivateAddresses{Allowlist: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}}
	holder := db.Begin()
	t.Cleanup(func() { holder.Rollback() })
	if err := repositories.SetWebhookPrivateAddresses(ctx, holder, open, "operator:first"); err != nil {
		t.Fatalf("the held change: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		done <- repositories.SetWebhookPrivateAddresses(ctx, db, destination.PrivateAddresses{Block: true,
			Allowlist: open.Allowlist}, "operator:second")
	}()
	awaitLockWait(t, db, "the second change")
	if err := holder.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("the second change: %v", err)
	}
	if countRows(t, db, `SELECT count(*) FROM audit_events WHERE actor_id = 'operator:second'
		AND before_state = ?::jsonb`, privateAddressesJSON(false, "10.0.0.0/8")) != 1 {
		t.Fatal("the second change's audit row does not record the first change as what it replaced")
	}
}

func privateAddressesJSON(block bool, allowlist ...string) string {
	encoded, _ := json.Marshal(map[string]any{"block_private_addresses": block, "allowlist": allowlist})
	return string(encoded)
}

func sameList(got any, want []string) bool {
	items, ok := got.([]any)
	if !ok || len(items) != len(want) {
		return false
	}
	for index, item := range items {
		if item != want[index] {
			return false
		}
	}
	return true
}
