package repositories_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Spellings RFC 3986 calls equal each registered a new endpoint with a new secret, so one receiver got every event
// twice, once under a secret it did not hold.
func TestSpellingsOfOneURLRegisterOneEndpoint(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	router := newWebhookAPIRouter(t, testutil.RuntimeRoleDB(t, db), webhookAPISigningKey)
	status, created := webhookCallAs(t, router, "integrator", http.MethodPost, "/api/v1/webhook-endpoints",
		`{"url":"https://hooks.example.com/fiatless"}`)
	if status != http.StatusCreated || created["url"] != "https://hooks.example.com/fiatless" {
		t.Fatalf("premise: register = %d %v", status, created)
	}
	for _, spelling := range []string{
		"https://HOOKS.example.com/fiatless", "HTTPS://hooks.example.com/fiatless",
		"https://hooks.example.com:443/fiatless", "https://hooks.example.com:0443/fiatless",
		"https://hooks.example.com/fiat%6Cess", "https://hooks.example.com/fiatless?",
		"https://hooks.example.com./fiatless", "https://hooks.example.com/fiatless#",
	} {
		status, again := webhookCallAs(t, router, "integrator", http.MethodPost, "/api/v1/webhook-endpoints",
			`{"url":"`+spelling+`"}`)
		if _, secret := again["secret"]; status != http.StatusOK || again["id"] != created["id"] || secret {
			t.Errorf("%s = %d %v, want the endpoint %v again without its secret", spelling, status, again, created["id"])
		}
	}
	// Equal too: an empty path and /, and an escape's hex in either case; a byte no URL holds raw is escaped.
	for _, pair := range [][2]string{
		{"https://hooks.example.com", "https://hooks.example.com/"},
		{"https://hooks.example.com/a%2fb", "https://hooks.example.com/a%2Fb"},
		{"https://hooks.example.com/q?a=1 2", "https://hooks.example.com/q?a=1%202"},
		{"https://[2001:4860:4860:0::88AA]:8443/x", "https://[2001:4860:4860::88aa]:8443/x"},
	} {
		_, first := webhookCallAs(t, router, "integrator", http.MethodPost, "/api/v1/webhook-endpoints",
			`{"url":"`+pair[0]+`"}`)
		_, second := webhookCallAs(t, router, "integrator", http.MethodPost, "/api/v1/webhook-endpoints",
			`{"url":"`+pair[1]+`"}`)
		if first["id"] == nil || first["id"] != second["id"] || first["url"] != pair[1] {
			t.Errorf("%s and %s registered %v and %v, stored as %v; want one endpoint stored as %s", pair[0], pair[1],
				first["id"], second["id"], first["url"], pair[1])
		}
	}
	// Different resources stay different: a trailing slash, another query order, a reserved character escaped.
	for _, other := range []string{
		"https://hooks.example.com/fiatless/", "https://hooks.example.com/fiatless?a=1&b=2",
		"https://hooks.example.com/fiatless?b=2&a=1", "https://hooks.example.com/fiat%3Bless",
		"https://hooks.example.com/fiat;less", "https://hooks.example.com:8443/fiatless",
	} {
		if status, body := webhookCallAs(t, router, "integrator", http.MethodPost, "/api/v1/webhook-endpoints",
			`{"url":"`+other+`"}`); status != http.StatusCreated || body["url"] != other {
			t.Errorf("%s = %d %v, want its own endpoint stored as sent", other, status, body)
		}
	}
}

// The dialer refused these later; registered, each took one of the 50 active slots and failed every delivery.
func TestRegistrationRefusesUnusableAndPrivateURLs(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	router := newWebhookAPIRouter(t, db, webhookAPISigningKey)
	for _, target := range []string{
		"https://:443/hook", "https://merchant.example:99999/hook", "https://merchant.example:0/hook",
		"https://10.0.0.1/hook", "https://169.254.169.254/latest/meta-data/", "https://[::1]/hook",
		"https://[fd00:ec2::254]/hook", "https://[::ffff:127.0.0.1]/hook", "https://[fe80::1%25eth0]/hook",
		"https://127.1/hook", "https://2130706433/hook", "https://0x7f.0.0.1/hook", "https://0x7f000001/hook",
		"https://merchant..example/hook", "https://./hook", "https://merchant.example/a/../hook",
		"https://merchant.example/./hook", "https://merchant.example/%2e%2e/hook", "https://merchant.example/q?a=%zz",
		"ftp://merchant.example/hook", "http://10.0.0.1/hook",
		// net/http would dial loopback for the first three: their IDNA forms are 127.0.0.1 and localhost.
		"https://\uff11\uff12\uff17\uff0e\uff10\uff0e\uff10\uff0e\uff11/hook", "https://127\u30020\u30020\u30021/hook",
		"https://\u24db\u24de\u24d2\u24d0\u24db\u24d7\u24de\u24e2\u24e3/hook", "https://h9-a\u202eb.example/hook",
		"https://caf%C3%A9.example/hook", "https://h\xe9.example/hook",
	} {
		if status, body := webhookCallAs(t, router, "integrator", http.MethodPost, "/api/v1/webhook-endpoints",
			`{"url":"`+target+`"}`); status != http.StatusBadRequest {
			t.Errorf("register %s = %d %v, want 400", target, status, body)
		}
	}
	if endpoints := countRows(t, db, `SELECT count(*) FROM webhook_endpoints`); endpoints != 0 {
		t.Fatalf("%d endpoints registered, want none", endpoints)
	}
	// Positive controls: a public literal, and with the operator's block off exactly what the allowlist lists.
	if status, body := webhookCallAs(t, router, "integrator", http.MethodPost, "/api/v1/webhook-endpoints",
		`{"url":"https://8.8.8.8/hook"}`); status != http.StatusCreated {
		t.Fatalf("a public address = %d %v", status, body)
	}
	if status, body := webhookCallAs(t, router, "integrator", http.MethodPost, "/api/v1/webhook-endpoints",
		`{"url":"https://xn--caf-dma.example/hook"}`); status != http.StatusCreated {
		t.Fatalf("an internationalized name in its xn-- form = %d %v", status, body)
	}
	testutil.AllowWebhookAddresses(t, db, "10.0.0.0/8")
	for target, want := range map[string]int{
		"https://10.0.0.1:8443/hook": http.StatusCreated, "https://169.254.169.254/latest/meta-data/": http.StatusBadRequest,
		"https://[::1]/hook": http.StatusBadRequest,
	} {
		if status, body := webhookCallAs(t, router, "integrator", http.MethodPost, "/api/v1/webhook-endpoints",
			`{"url":"`+target+`"}`); status != want {
			t.Errorf("with 10.0.0.0/8 allowed, register %s = %d %v, want %d", target, status, body, want)
		}
	}
}

// The integrator's choice: http is one more scheme, its default port spelled away as https's is.
func TestAnEndpointMayTakePlainHTTP(t *testing.T) {
	router := newWebhookAPIRouter(t, testutil.NewPostgresDB(t), webhookAPISigningKey)
	status, created := webhookCallAs(t, router, "integrator", http.MethodPost, "/api/v1/webhook-endpoints",
		`{"url":"http://hooks.example.com:80/fiatless"}`)
	if status != http.StatusCreated || created["url"] != "http://hooks.example.com/fiatless" || created["secret"] == nil {
		t.Fatalf("register over http = %d %v, want it stored without its default port and its secret shown", status,
			created)
	}
	for url, same := range map[string]bool{
		"HTTP://hooks.example.com/fiatless": true, "https://hooks.example.com/fiatless": false,
		"http://hooks.example.com:443/fiatless": false,
	} {
		_, again := webhookCallAs(t, router, "integrator", http.MethodPost, "/api/v1/webhook-endpoints",
			`{"url":"`+url+`"}`)
		if (again["id"] == created["id"]) != same {
			t.Errorf("%s registered %v; the http endpoint is %v, want the same endpoint %t", url, again["id"],
				created["id"], same)
		}
	}
}

// Two re-registrations of one URL: the second waits for the first and reads its change, so no audit row records a
// stale before-state and nothing is written twice.
func TestAReRegistrationWaitsForAConcurrentOneAndReadsItsChange(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	ctx := context.Background()
	store := repositoriestest.NewExternalStore(t, db)
	confirmed := repositories.WebhookEndpointSettings{Events: &[]string{"transaction.confirmed"}}
	first, _, err := store.RegisterWebhookEndpoint(ctx, repositories.RegisterWebhookEndpointParams{
		URL: "https://hooks.example.com/race", RegisteredBy: "integrator"})
	if err != nil || first.Events != nil {
		t.Fatalf("premise: register = %+v, %v", first, err)
	}
	holder := db.Begin()
	t.Cleanup(func() { holder.Rollback() })
	if _, _, err := repositoriestest.NewExternalStore(t, holder).RegisterWebhookEndpoint(ctx, repositories.RegisterWebhookEndpointParams{
		URL: "https://hooks.example.com/race", RegisteredBy: "first-key", WebhookEndpointSettings: confirmed}); err != nil {
		t.Fatalf("the held re-registration: %v", err)
	}
	done := make(chan error, 1)
	var second repositories.WebhookEndpointRecord
	go func() {
		var err error
		second, _, err = store.RegisterWebhookEndpoint(ctx, repositories.RegisterWebhookEndpointParams{
			URL: "https://HOOKS.example.com:443/race", RegisteredBy: "second-key", WebhookEndpointSettings: confirmed})
		done <- err
	}()
	awaitLockWait(t, db, "the second re-registration")
	if err := holder.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil || second.ID != first.ID || len(second.Events) != 1 {
		t.Fatalf("the second re-registration = %+v, %v; want the endpoint with transaction.confirmed alone", second, err)
	}
	var rows []string
	if err := db.Raw(`SELECT actor_id || ' ' || (before_state->'events' = 'null'::jsonb)::text FROM audit_events
		WHERE action = 'webhook_endpoint.update'`).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0] != "operator:first-key true" {
		t.Fatalf("audit rows %q, want only the first key's change from every type", rows)
	}
}

// Two first registrations of one URL in two spellings: the loser's insert meets the winner's row and answers with it.
func TestTwoFirstRegistrationsInTwoSpellingsShareOneEndpoint(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	ctx := context.Background()
	holder := db.Begin()
	t.Cleanup(func() { holder.Rollback() })
	winner, created, err := repositoriestest.NewExternalStore(t, holder).RegisterWebhookEndpoint(ctx,
		repositories.RegisterWebhookEndpointParams{URL: "https://hooks.example.com/first", RegisteredBy: "first-key"})
	if err != nil || !created {
		t.Fatalf("the held registration = %+v, %v, %v", winner, created, err)
	}
	store := repositoriestest.NewExternalStore(t, db)
	done := make(chan error, 1)
	var loser repositories.WebhookEndpointRecord
	var loserCreated bool
	go func() {
		var err error
		loser, loserCreated, err = store.RegisterWebhookEndpoint(ctx, repositories.RegisterWebhookEndpointParams{
			URL: "https://hooks.example.com./first", RegisteredBy: "second-key"})
		done <- err
	}()
	awaitLockWait(t, db, "the second registration")
	if err := holder.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil || loserCreated || loser.ID != winner.ID {
		t.Fatalf("the second registration = %+v, created %v, %v; want the winner's endpoint %s", loser, loserCreated,
			err, winner.ID)
	}
	if endpoints := countRows(t, db, `SELECT count(*) FROM webhook_endpoints`); endpoints != 1 {
		t.Fatalf("%d endpoints, want one", endpoints)
	}
}

// No door revives a disabled endpoint, and the runtime role cannot either: its URL registers a new endpoint, with a
// new secret, and the disabled one stays as it was.
func TestADisabledEndpointsURLRegistersANewEndpoint(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	runtime := testutil.RuntimeRoleDB(t, db)
	router := newWebhookAPIRouter(t, runtime, webhookAPISigningKey)
	status, created := webhookCallAs(t, router, "integrator", http.MethodPost, "/api/v1/webhook-endpoints",
		`{"url":"https://merchant.example.com/f18"}`)
	if status != http.StatusCreated {
		t.Fatalf("premise: register = %d %v", status, created)
	}
	id := uuid.MustParse(created["id"].(string))
	if status, _ := webhookCallAs(t, router, "integrator", http.MethodPost,
		"/api/v1/webhook-endpoints/"+id.String()+"/disable", ""); status != http.StatusOK {
		t.Fatalf("premise: disable = %d", status)
	}
	err := runtime.Exec(`UPDATE webhook_endpoints SET status = 'active', updated_at = clock_timestamp() WHERE id = ?`,
		id).Error
	testutil.RequireRefusal(t, err, "55000", "a disabled webhook endpoint stays disabled", "revive a disabled endpoint")

	status, again := webhookCallAs(t, router, "integrator", http.MethodPost, "/api/v1/webhook-endpoints",
		`{"url":"https://merchant.example.com/f18","events":["payout.failed"]}`)
	if status != http.StatusCreated || again["id"] == created["id"] || again["status"] != "active" ||
		again["secret"] == nil || again["secret"] == created["secret"] {
		t.Fatalf("registering the disabled URL again = %d %v, want a new active endpoint with its own secret", status, again)
	}
	// The URL is unique among active endpoints only: a second active one at it is refused by the schema.
	err = runtime.Exec(`INSERT INTO webhook_endpoints (id, url) VALUES (gen_random_uuid(), ?)`,
		"https://merchant.example.com/f18").Error
	testutil.RequireRefusal(t, err, "23505", "uq_webhook_endpoints_active_url", "a second active endpoint at one URL")
	var disabled string
	if err := db.Raw(`SELECT status || ' ' || coalesce(to_json(events)::text, 'every type') FROM webhook_endpoints
		WHERE id = ?`, id).Scan(&disabled).Error; err != nil || disabled != "disabled every type" {
		t.Fatalf("the disabled endpoint reads %q (%v), want it left as it was", disabled, err)
	}
}

func awaitLockWait(t *testing.T, db *gorm.DB, who string) {
	t.Helper()
	for waits := 0; countRows(t, db, `SELECT count(*) FROM pg_locks AS lock JOIN pg_stat_activity AS session
	                                    ON session.pid = lock.pid
	                                   WHERE NOT lock.granted AND session.datname = current_database()`) == 0; waits++ {
		if waits == 1000 {
			t.Fatalf("%s never waited behind the held transaction", who)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
