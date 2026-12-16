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
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/reqctx"
	"github.com/devforth/fiatless/application/backend/internal/routes"
	"github.com/devforth/fiatless/application/backend/internal/routes/publicapi"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// 34 raw bytes; the signer requires at least 32.
const webhookAPISigningKey = "d2Vlay13ZWJob29rLXNpZ25pbmcta2V5LWZvci10ZXN0cw"

func newWebhookAPIRouter(t *testing.T, db *gorm.DB, signingKey string) *routes.Router {
	t.Helper()
	router := routes.NewRouter()
	publicapi.NewHandler(
		repositoriestest.NewExternalStore(t, db),
		config.WebhookConfig{SigningKey: signingKey},
	).Register(router)
	return router
}

func webhookAPICall(
	t *testing.T,
	router *routes.Router,
	method, target, body string,
) (int, map[string]any) {
	t.Helper()
	digest := sha256.Sum256([]byte("webhook-api-secret"))
	keys := fmt.Sprintf(
		`[{"id":"webhook-key","sha256":%q,"scopes":["webhooks:manage"]}]`,
		hex.EncodeToString(digest[:]))
	verifier, err := apiauth.NewVerifier(keys)
	if err != nil {
		t.Fatalf("construct webhook API verifier: %v", err)
	}
	principal, ok := verifier.Authenticate("webhook-api-secret")
	if !ok {
		t.Fatal("authenticate webhook API principal")
	}

	var reader *strings.Reader
	if body != "" {
		reader = strings.NewReader(body)
	} else {
		reader = strings.NewReader("")
	}
	request := httptest.NewRequest(method, target, reader)
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	ctx := apiauth.WithPrincipal(request.Context(), principal)
	request = request.WithContext(reqctx.WithRequestID(ctx, "webhook-api-test"))

	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)

	document := map[string]any{}
	if response.Body.Len() > 0 {
		decoder := json.NewDecoder(response.Body)
		decoder.UseNumber()
		if err := decoder.Decode(&document); err != nil {
			t.Fatalf("decode %s %s response: %v", method, target, err)
		}
	}
	return response.Code, document
}

// The error body's code, and its field when it names one.
func apiErrorOf(t *testing.T, document map[string]any) (code, field, message string) {
	t.Helper()
	body, ok := document["error"].(map[string]any)
	if !ok {
		t.Fatalf("no error body in %#v", document)
	}
	code, _ = body["code"].(string)
	field, _ = body["field"].(string)
	message, _ = body["message"].(string)
	return code, field, message
}

func TestWebhookEndpointAPILifecycle(t *testing.T) {
	t.Parallel()
	router := newWebhookAPIRouter(t, testutil.NewPostgresDB(t), webhookAPISigningKey)

	status, created := webhookAPICall(t, router, http.MethodPost, "/api/v1/webhook-endpoints",
		`{"url":"https://merchant.example.com/hooks/fiatless","description":"primary"}`)
	if status != http.StatusCreated {
		t.Fatalf("register status = %d body = %#v", status, created)
	}
	secret, _ := created["secret"].(string)
	if !strings.HasPrefix(secret, "whsec_") {
		t.Fatalf("registration did not return a usable secret: %#v", created)
	}
	if created["status"] != "active" || created["events"] != nil {
		t.Fatalf("registered endpoint = %#v, want active with every event type", created)
	}
	for _, gone := range []string{"secret_version", "disabled_reason_code", "transaction_detected"} {
		if _, present := created[gone]; present {
			t.Errorf("the endpoint still carries %s: %#v", gone, created)
		}
	}
	endpointID, _ := created["id"].(string)

	status, replayed := webhookAPICall(t, router, http.MethodPost, "/api/v1/webhook-endpoints",
		`{"url":"https://merchant.example.com/hooks/fiatless","description":"primary"}`)
	if _, leaked := replayed["secret"]; status != http.StatusOK || replayed["id"] != endpointID || leaked {
		t.Fatalf("re-registration status = %d body = %#v", status, replayed)
	}

	status, updated := webhookAPICall(t, router, http.MethodPost, "/api/v1/webhook-endpoints/"+endpointID,
		`{"events":["payout.failed","transaction.confirmed"],"description":"payments"}`)
	if status != http.StatusOK || fmt.Sprint(updated["events"]) != "[transaction.confirmed payout.failed]" ||
		updated["description"] != "payments" {
		t.Fatalf("update status = %d body = %#v", status, updated)
	}
	if status, refused := webhookAPICall(t, router, http.MethodPost, "/api/v1/webhook-endpoints/"+endpointID,
		`{}`); status != http.StatusBadRequest {
		t.Fatalf("an update that sends nothing = %d %#v, want 400", status, refused)
	}
	if status, refused := webhookAPICall(t, router, http.MethodPost, "/api/v1/webhook-endpoints/"+endpointID,
		`{"events":[]}`); status != http.StatusBadRequest {
		t.Fatalf("an empty events list = %d %#v, want 400", status, refused)
	} else if code, field, _ := apiErrorOf(t, refused); code != "invalid_request" || field != "events" {
		t.Fatalf("an empty events list answered %s on %q, want invalid_request on events", code, field)
	}

	status, listed := webhookAPICall(t, router, http.MethodGet, "/api/v1/webhook-endpoints?status=active", "")
	if status != http.StatusOK {
		t.Fatalf("list status = %d body = %#v", status, listed)
	}
	data, _ := listed["data"].([]any)
	if len(data) != 1 {
		t.Fatalf("listed %d endpoints, want 1", len(data))
	}
	if _, leaked := data[0].(map[string]any)["secret"]; leaked {
		t.Fatal("listing an endpoint disclosed its signing secret")
	}
	if status, refused := webhookAPICall(t, router, http.MethodGet, "/api/v1/webhook-endpoints?status=paused",
		""); status != http.StatusBadRequest {
		t.Fatalf("an unknown status filter = %d %#v, want 400", status, refused)
	}

	status, rotated := webhookAPICall(t, router, http.MethodPost,
		"/api/v1/webhook-endpoints/"+endpointID+"/rotate-secret", "")
	if status != http.StatusOK || rotated["secret"] == nil || rotated["secret"] == secret {
		t.Fatalf("rotate status = %d body = %#v, want a new secret", status, rotated)
	}

	// Disable takes no body: one sent is not read.
	status, disabled := webhookAPICall(t, router, http.MethodPost,
		"/api/v1/webhook-endpoints/"+endpointID+"/disable", `{"reason_code":"merchant_offboarded"}`)
	if status != http.StatusOK || disabled["status"] != "disabled" {
		t.Fatalf("disable status = %d body = %#v", status, disabled)
	}
	if _, leaked := disabled["secret"]; leaked {
		t.Fatal("disabling an endpoint disclosed its signing secret")
	}
	if status, again := webhookAPICall(t, router, http.MethodPost,
		"/api/v1/webhook-endpoints/"+endpointID+"/disable", ""); status != http.StatusOK || again["status"] != "disabled" {
		t.Fatalf("repeat disable status = %d body = %#v", status, again)
	}

	for name, call := range map[string][2]string{
		"rotate":     {"/api/v1/webhook-endpoints/" + endpointID + "/rotate-secret", ""},
		"update":     {"/api/v1/webhook-endpoints/" + endpointID, `{"events":null}`},
		"test event": {"/api/v1/webhook-endpoints/" + endpointID + "/test", ""},
	} {
		status, refused := webhookAPICall(t, router, http.MethodPost, call[0], call[1])
		if status != http.StatusConflict {
			t.Errorf("%s on a disabled endpoint = %d %#v, want 409", name, status, refused)
			continue
		}
		if code, _, message := apiErrorOf(t, refused); code != "webhook_endpoint_disabled" || !strings.Contains(message,
			"register its URL again") {
			t.Errorf("%s on a disabled endpoint answered %s %q, want webhook_endpoint_disabled", name, code, message)
		}
	}
}

// A URL the install cannot deliver to is a 400 naming url and why; a member it does not know is refused too.
func TestWebhookEndpointAPIRejectsUnusableDestinations(t *testing.T) {
	t.Parallel()
	router := newWebhookAPIRouter(t, testutil.NewPostgresDB(t), webhookAPISigningKey)

	for _, test := range []struct {
		name, body, field, message string
	}{
		{"neither http nor https", `{"url":"ftp://merchant.example.com/hooks"}`, "url", "url must use http or https"},
		{"missing url", `{"url":""}`, "url", "url is required and must be at most 2048 characters"},
		{"credentials in url", `{"url":"https://user:pass@merchant.example.com/hooks"}`, "url",
			"url must have a host and carry no credentials or fragment"},
		{"a private address", `{"url":"https://10.0.0.1/hooks"}`, "url",
			"url must name a public address, or a private one the operator allows"},
		{"a host that is not ASCII", `{"url":"https://\uff11\uff12\uff17\uff0e\uff10\uff0e\uff10\uff0e\uff11/hooks"}`, "url",
			"url host must be ASCII; write an internationalized name in its xn-- form"},
		{"an event type of no endpoint", `{"url":"https://merchant.example.com/hooks","events":["sweep.settled"]}`,
			"events[0]", "events[0] is not an event type an endpoint can choose"},
		{"events of the wrong type", `{"url":"https://merchant.example.com/hooks","events":"all"}`, "events",
			"events must be a list of event types, or null for every type"},
		{"unknown field", `{"url":"https://merchant.example.com/hooks","callback":"x"}`, "", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			status, body := webhookAPICall(t, router,
				http.MethodPost, "/api/v1/webhook-endpoints", test.body)
			if status != http.StatusBadRequest {
				t.Fatalf("status = %d body = %#v", status, body)
			}
			if code, field, message := apiErrorOf(t, body); code != "invalid_request" || field != test.field ||
				test.message != "" && message != test.message {
				t.Fatalf("answered %s on %q: %q; want invalid_request on %q: %q", code, field, message, test.field,
					test.message)
			}
		})
	}
}

// One more active endpoint than the quota is a 409 that names the limit, without the database's wording.
func TestTheEndpointLimitIsANamedConflict(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	router := newWebhookAPIRouter(t, db, webhookAPISigningKey)
	testutil.MustExec(t, db, `INSERT INTO webhook_endpoints (id, url)
		SELECT gen_random_uuid(), 'https://merchant.example.com/limit/' || n FROM generate_series(1, 50) AS n`)
	status, refused := webhookAPICall(t, router, http.MethodPost, "/api/v1/webhook-endpoints",
		`{"url":"https://merchant.example.com/limit/51"}`)
	if status != http.StatusConflict {
		t.Fatalf("the 51st endpoint = %d %#v, want 409", status, refused)
	}
	if code, _, message := apiErrorOf(t, refused); code != "webhook_endpoint_limit_reached" ||
		message != "at most 50 webhook endpoints can be active; disable one first" {
		t.Fatalf("the 51st endpoint answered %s %q, want webhook_endpoint_limit_reached", code, message)
	}
	testutil.MustExec(t, db, `UPDATE webhook_endpoints SET status = 'disabled', updated_at = clock_timestamp()
		WHERE url = 'https://merchant.example.com/limit/1'`)
	if status, created := webhookAPICall(t, router, http.MethodPost, "/api/v1/webhook-endpoints",
		`{"url":"https://merchant.example.com/limit/51"}`); status != http.StatusCreated {
		t.Fatalf("with one disabled, the 50th active endpoint = %d %#v, want 201", status, created)
	}
}

// A test event reaches one endpoint whatever it chose, is listed and read as every delivery is, and replays.
func TestATestEventIsADeliveryLikeAnyOther(t *testing.T) {
	t.Parallel()
	router := newWebhookAPIRouter(t, testutil.NewPostgresDB(t), webhookAPISigningKey)
	_, endpoint := webhookAPICall(t, router, http.MethodPost, "/api/v1/webhook-endpoints",
		`{"url":"https://merchant.example.com/hooks/test","events":["payout.failed"]}`)
	_, other := webhookAPICall(t, router, http.MethodPost, "/api/v1/webhook-endpoints",
		`{"url":"https://merchant.example.com/hooks/other"}`)
	endpointID, _ := endpoint["id"].(string)

	status, sent := webhookAPICall(t, router, http.MethodPost, "/api/v1/webhook-endpoints/"+endpointID+"/test", "")
	event, _ := sent["event"].(map[string]any)
	if status != http.StatusCreated || sent["endpoint_id"] != endpointID || sent["status"] != "pending" ||
		event["type"] != "endpoint.test" {
		t.Fatalf("test event = %d %#v, want a pending endpoint.test delivery to %s", status, sent, endpointID)
	}
	deliveryID, _ := sent["id"].(string)
	eventID, _ := event["id"].(string)

	status, read := webhookAPICall(t, router, http.MethodGet, "/api/v1/webhook-deliveries/"+deliveryID, "")
	body, _ := read["event"].(map[string]any)
	data, _ := body["data"].(map[string]any)
	// The envelope is the event's id, type, time and data alone; data names the endpoint.
	if status != http.StatusOK || body["id"] != eventID || body["type"] != "endpoint.test" || len(body) != 4 ||
		data["endpoint_id"] != endpointID {
		t.Fatalf("the delivery read = %d %#v, want the test event's body", status, read)
	}
	if status, missing := webhookAPICall(t, router, http.MethodGet, "/api/v1/webhook-deliveries/"+uuid.NewString(),
		""); status != http.StatusNotFound {
		t.Fatalf("an unknown delivery = %d %#v, want 404", status, missing)
	}

	for query, want := range map[string]int{
		"?event_type=endpoint.test":                           1,
		"?event_id=" + eventID:                                1,
		"?event_type=payout.failed":                           0,
		"?endpoint_id=" + fmt.Sprint(other["id"]):             0,
		"?event_type=endpoint.test&endpoint_id=" + endpointID: 1,
	} {
		status, page := webhookAPICall(t, router, http.MethodGet, "/api/v1/webhook-deliveries"+query, "")
		if rows, _ := page["data"].([]any); status != http.StatusOK || len(rows) != want {
			t.Errorf("deliveries%s = %d with %d rows, want %d", query, status, len(rows), want)
		}
	}
	for query, field := range map[string]string{
		"?event_type=sweep.settled":        "event_type",
		"?event_id=" + uuid.NewString():    "event_id",
		"?event_id=not-a-uuid":             "event_id",
		"?endpoint_id=" + uuid.NewString(): "endpoint_id",
	} {
		status, refused := webhookAPICall(t, router, http.MethodGet, "/api/v1/webhook-deliveries"+query, "")
		if code, named, _ := apiErrorOf(t, refused); status != http.StatusBadRequest || code != "invalid_request" ||
			named != field {
			t.Errorf("deliveries%s = %d %s on %q, want 400 on %s", query, status, code, named, field)
		}
	}
	if status, refused := webhookAPICall(t, router, http.MethodPost, "/api/v1/webhook-deliveries/"+deliveryID+"/replay",
		""); status != http.StatusConflict {
		t.Fatalf("replaying a pending delivery = %d %#v, want 409", status, refused)
	} else if code, _, message := apiErrorOf(t, refused); code != "webhook_delivery_not_failed" ||
		message != "only a failed or delivered delivery can be replayed; this one is pending" {
		t.Fatalf("replaying a pending delivery answered %s %q, want webhook_delivery_not_failed", code, message)
	}
}

// The spec's maxLength 255 and ck_webhook_endpoints_description_length count characters: 255 two-byte letters are
// a description, 256 are not.
func TestAWebhookDescriptionIsCountedInCharacters(t *testing.T) {
	t.Parallel()
	router := newWebhookAPIRouter(t, testutil.NewPostgresDB(t), webhookAPISigningKey)
	for index, c := range []struct {
		description string
		want        int
	}{{strings.Repeat("é", 255), http.StatusCreated}, {strings.Repeat("é", 256), http.StatusBadRequest}} {
		status, body := webhookAPICall(t, router, http.MethodPost, "/api/v1/webhook-endpoints",
			fmt.Sprintf(`{"url":"https://merchant.example.com/hooks/%d","description":%q}`, index, c.description))
		if status != c.want {
			t.Errorf("a description of %d characters answered %d, want %d: %#v", len([]rune(c.description)), status,
				c.want, body)
		}
	}
}
