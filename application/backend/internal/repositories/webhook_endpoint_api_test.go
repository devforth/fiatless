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
	"time"

	"fiatless/internal/apiauth"
	"fiatless/internal/config"
	"fiatless/internal/reqctx"
	"fiatless/internal/routes"
	"fiatless/internal/routes/publicapi"
	"fiatless/internal/testutil"

	"gorm.io/gorm"
)

// webhookAPISigningKey is 34 raw bytes; the signer requires at least 32.
const webhookAPISigningKey = "d2Vlay13ZWJob29rLXNpZ25pbmcta2V5LWZvci10ZXN0cw"

func newWebhookAPIRouter(t *testing.T, db *gorm.DB, signingKey string) *routes.Router {
	t.Helper()
	router := routes.NewRouter()
	publicapi.NewHandler(
		newExternalStore(t, db),
		config.APICursorConfig{
			KeyID:   "test-v1",
			HMACKey: "a2tra2tra2tra2tra2tra2tra2tra2tra2tra2tra2s",
			TTL:     15 * time.Minute,
		},
		config.WebhookConfig{
			SigningKey:     signingKey,
			RequestTimeout: 10 * time.Second,
			LeaseDuration:  2 * time.Minute,
		},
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
		`[{"id":"webhook-key","project_id":%q,"sha256":%q,"scopes":["webhooks:manage"]}]`,
		defaultExternalProjectID, hex.EncodeToString(digest[:]))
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

// TestWebhookEndpointAPILifecycle proves the integrator-facing contract:
// registration hands back a secret, re-registering the same URL is idempotent
// rather than duplicating, listing never leaks the secret, rotation issues a
// new one, and a disabled endpoint stops accepting rotation.
func TestWebhookEndpointAPILifecycle(t *testing.T) {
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
	if created["status"] != "active" || created["secret_version"].(json.Number).String() != "1" {
		t.Fatalf("registered endpoint = %#v", created)
	}
	endpointID, _ := created["id"].(string)

	// A retried registration must recover the same endpoint and secret rather
	// than creating a second destination that would double every callback.
	status, replayed := webhookAPICall(t, router, http.MethodPost, "/api/v1/webhook-endpoints",
		`{"url":"https://merchant.example.com/hooks/fiatless","description":"primary"}`)
	if status != http.StatusOK || replayed["id"] != endpointID || replayed["secret"] != secret {
		t.Fatalf("re-registration status = %d body = %#v", status, replayed)
	}

	status, listed := webhookAPICall(t, router, http.MethodGet, "/api/v1/webhook-endpoints", "")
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

	status, rotated := webhookAPICall(t, router, http.MethodPost,
		"/api/v1/webhook-endpoints/"+endpointID+"/rotate-secret", "")
	if status != http.StatusOK {
		t.Fatalf("rotate status = %d body = %#v", status, rotated)
	}
	if rotated["secret"] == secret {
		t.Fatal("rotation returned the previous secret")
	}
	if rotated["secret_version"].(json.Number).String() != "2" {
		t.Fatalf("rotated endpoint = %#v", rotated)
	}

	status, disabled := webhookAPICall(t, router, http.MethodPost,
		"/api/v1/webhook-endpoints/"+endpointID+"/disable", `{"reason_code":"merchant_offboarded"}`)
	if status != http.StatusOK || disabled["status"] != "disabled" ||
		disabled["disabled_reason_code"] != "merchant_offboarded" {
		t.Fatalf("disable status = %d body = %#v", status, disabled)
	}
	if _, leaked := disabled["secret"]; leaked {
		t.Fatal("disabling an endpoint disclosed its signing secret")
	}

	// Disabling twice must not rewrite the recorded reason.
	status, again := webhookAPICall(t, router, http.MethodPost,
		"/api/v1/webhook-endpoints/"+endpointID+"/disable", `{"reason_code":"something_else"}`)
	if status != http.StatusOK || again["disabled_reason_code"] != "merchant_offboarded" {
		t.Fatalf("repeat disable status = %d body = %#v", status, again)
	}

	status, refused := webhookAPICall(t, router, http.MethodPost,
		"/api/v1/webhook-endpoints/"+endpointID+"/rotate-secret", "")
	if status != http.StatusConflict {
		t.Fatalf("rotating a disabled endpoint status = %d body = %#v", status, refused)
	}
}

// TestWebhookEndpointAPIRejectsUnusableDestinations proves a destination that
// could never be delivered to is refused at registration, not at every future
// event.
func TestWebhookEndpointAPIRejectsUnusableDestinations(t *testing.T) {
	router := newWebhookAPIRouter(t, testutil.NewPostgresDB(t), webhookAPISigningKey)

	for _, test := range []struct {
		name string
		body string
	}{
		{"plaintext", `{"url":"http://merchant.example.com/hooks"}`},
		{"missing url", `{"url":""}`},
		{"credentials in url", `{"url":"https://user:pass@merchant.example.com/hooks"}`},
		{"unknown field", `{"url":"https://merchant.example.com/hooks","callback":"x"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			status, body := webhookAPICall(t, router,
				http.MethodPost, "/api/v1/webhook-endpoints", test.body)
			if status != http.StatusBadRequest {
				t.Fatalf("status = %d body = %#v", status, body)
			}
		})
	}
}

// TestWebhookEndpointAPIRefusesWhenUnconfigured proves a deployment with no
// signing key does not hand out endpoints it could never sign for.
func TestWebhookEndpointAPIRefusesWhenUnconfigured(t *testing.T) {
	router := newWebhookAPIRouter(t, testutil.NewPostgresDB(t), "")

	status, body := webhookAPICall(t, router, http.MethodPost, "/api/v1/webhook-endpoints",
		`{"url":"https://merchant.example.com/hooks"}`)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d body = %#v", status, body)
	}
	errorDetail, _ := body["error"].(map[string]any)
	if errorDetail["code"] != "webhooks_unavailable" {
		t.Fatalf("error body = %#v", body)
	}
}
