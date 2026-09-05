package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/apiauth"
	"fiatless/internal/app"
	appchains "fiatless/internal/app/chains"
	"fiatless/internal/config"
	"fiatless/internal/ops"
	"fiatless/internal/repositories"
	"fiatless/internal/routes"
	"fiatless/internal/routes/publicapi"
	"fiatless/internal/testutil"
)

// TestDurableAPIKeyLifecycleAtTheHTTPBoundary exercises the whole lane through
// the router the deployment actually mounts.
//
// One container, one router per subtest: everything the subtests assert has to
// survive the real middleware chain — requestID, recoverPanic, limitBody and
// authorizeAPI in that order — rather than a hand-assembled handler.
func TestDurableAPIKeyLifecycleAtTheHTTPBoundary(t *testing.T) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	defer cleanup()

	t.Run("revoked key stops working without a restart", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		key := issueKey(t, db, apiauth.ScopeAdminMetrics, 100)
		// Built once, before the revocation, and never rebuilt.
		router := mainnetRouter(t, db)

		if status, _ := call(t, router, http.MethodGet, "/api/v1/metrics", key.Secret); status != http.StatusOK {
			t.Fatalf("live key status = %d", status)
		}
		if _, err := ops.RevokeAPIKey(context.Background(), db, ops.RevokeAPIKeyRequest{
			KeyID: key.KeyID, Operator: "responder@example.test", Reason: "leaked",
		}); err != nil {
			t.Fatalf("RevokeAPIKey: %v", err)
		}
		status, response := call(t, router, http.MethodGet, "/api/v1/metrics", key.Secret)
		if status != http.StatusUnauthorized {
			t.Fatalf("revoked key status = %d, want 401; body=%s", status, response.Body.String())
		}
		if got := response.Header().Get("WWW-Authenticate"); got != bearerChallenge {
			t.Fatalf("WWW-Authenticate = %q", got)
		}
	})

	t.Run("expired key is refused", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		key := issueKeyWithExpiry(t, db, apiauth.ScopeAdminMetrics, 1500*time.Millisecond)
		router := mainnetRouter(t, db)

		if status, _ := call(t, router, http.MethodGet, "/api/v1/metrics", key.Secret); status != http.StatusOK {
			t.Fatalf("unexpired key status = %d", status)
		}
		waitForExpiry(t, db, key.KeyID)
		if status, _ := call(t, router, http.MethodGet, "/api/v1/metrics", key.Secret); status != http.StatusUnauthorized {
			t.Fatalf("expired key status = %d, want 401", status)
		}
	})

	t.Run("the limiter refuses past the limit and says so", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		key := issueKey(t, db, apiauth.ScopeAdminMetrics, 2)
		router := mainnetRouter(t, db)

		for attempt := 1; attempt <= 2; attempt++ {
			status, response := call(t, router, http.MethodGet, "/api/v1/metrics", key.Secret)
			if status != http.StatusOK {
				t.Fatalf("request %d status = %d, want 200", attempt, status)
			}
			// Every authenticated response advertises the budget, so a client
			// never has to be refused to discover it.
			if got := response.Header().Get(headerRateLimit); got != "2" {
				t.Fatalf("request %d %s = %q, want 2", attempt, headerRateLimit, got)
			}
			wantRemaining := strconv.Itoa(2 - attempt)
			if got := response.Header().Get(headerRateLimitRemaining); got != wantRemaining {
				t.Fatalf("request %d %s = %q, want %q", attempt, headerRateLimitRemaining, got, wantRemaining)
			}
			if response.Header().Get(headerRetryAfter) != "" {
				t.Fatalf("request %d advertised Retry-After while still inside the limit", attempt)
			}
			if reset, err := strconv.Atoi(response.Header().Get(headerRateLimitReset)); err != nil || reset < 1 || reset > 60 {
				t.Fatalf("request %d %s = %q", attempt, headerRateLimitReset,
					response.Header().Get(headerRateLimitReset))
			}
		}

		status, response := call(t, router, http.MethodGet, "/api/v1/metrics", key.Secret)
		if status != http.StatusTooManyRequests {
			t.Fatalf("third request status = %d, want 429; body=%s", status, response.Body.String())
		}
		retryAfter, err := strconv.Atoi(response.Header().Get(headerRetryAfter))
		if err != nil || retryAfter < 1 || retryAfter > 60 {
			t.Fatalf("Retry-After = %q", response.Header().Get(headerRetryAfter))
		}
		if got := response.Header().Get(headerRateLimitRemaining); got != "0" {
			t.Fatalf("%s = %q, want 0", headerRateLimitRemaining, got)
		}
		var legacy struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &legacy); err != nil || legacy.Error != "rate limited" {
			t.Fatalf("legacy 429 body = %s", response.Body.String())
		}
	})

	t.Run("the project ceiling binds across the project's keys", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		first := issueKey(t, db, apiauth.ScopeAdminMetrics, 100)
		second := issueKeyForProject(t, db, first.ProjectID, apiauth.ScopeAdminMetrics, 100)
		if _, err := ops.SetAPIRateLimit(context.Background(), db, ops.SetAPIRateLimitRequest{
			ProjectID: first.ProjectID, RequestsPerMin: 2,
			Operator: "operator@example.test", Reason: "tenant is hurting the deployment",
		}); err != nil {
			t.Fatalf("SetAPIRateLimit: %v", err)
		}
		router := mainnetRouter(t, db)

		// Two different keys, one project ceiling. A per-key-only limiter would
		// let each of them spend the full allowance.
		if status, _ := call(t, router, http.MethodGet, "/api/v1/metrics", first.Secret); status != http.StatusOK {
			t.Fatalf("first key status = %d", status)
		}
		if status, _ := call(t, router, http.MethodGet, "/api/v1/metrics", second.Secret); status != http.StatusOK {
			t.Fatalf("second key status = %d", status)
		}
		status, response := call(t, router, http.MethodGet, "/api/v1/metrics", second.Secret)
		if status != http.StatusTooManyRequests {
			t.Fatalf("project ceiling did not bind: status = %d, body=%s", status, response.Body.String())
		}
	})

	t.Run("the public contract renders a coded 429", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		key := issueKey(t, db, apiauth.ScopeLedgerRead, 1)
		router := mainnetRouter(t, db)

		// The first call spends the allowance. Its own status is irrelevant —
		// this router mounts the public handler with no store — but it must not
		// already be the refusal, or the assertion below would be vacuous.
		if status, _ := call(t, router, http.MethodGet, "/api/v1/networks", key.Secret); status == http.StatusTooManyRequests {
			t.Fatal("the first request was already refused")
		}
		status, response := call(t, router, http.MethodGet, "/api/v1/networks", key.Secret)
		if status != http.StatusTooManyRequests {
			t.Fatalf("status = %d, want 429; body=%s", status, response.Body.String())
		}
		var body struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
			RequestID string `json:"request_id"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode %s: %v", response.Body.String(), err)
		}
		if body.Error.Code != "rate_limited" || body.Error.Message == "" || body.RequestID == "" {
			t.Fatalf("public 429 body = %s", response.Body.String())
		}
		if response.Header().Get(headerRetryAfter) == "" {
			t.Fatal("public 429 carried no Retry-After")
		}
	})

	t.Run("a bootstrap key still works and is still counted", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		// No durable rows at all: this is a deployment that upgraded with only
		// API_AUTH_KEYS_JSON set.
		router := mainnetRouter(t, db)
		status, response := call(t, router, http.MethodGet, "/api/v1/metrics", bootstrapSecret)
		if status != http.StatusOK {
			t.Fatalf("bootstrap key stopped working after the upgrade: %d", status)
		}
		if got := response.Header().Get(headerRateLimit); got != strconv.Itoa(apiauth.DefaultKeyRequestsPerMinute) {
			t.Fatalf("bootstrap %s = %q, want the package default", headerRateLimit, got)
		}
		var counted int64
		if err := db.Raw(`
			SELECT count(*) FROM api_rate_limit_counters WHERE subject_id = 'bootstrap-metrics'
		`).Scan(&counted).Error; err != nil {
			t.Fatalf("read counters: %v", err)
		}
		if counted != 1 {
			t.Fatalf("bootstrap request was not counted: %d counter rows", counted)
		}
	})
}

// bootstrapSecret is the API_AUTH_KEYS_JSON credential every router below
// carries, standing in for a deployment that has not migrated yet.
const bootstrapSecret = "bootstrap-metrics-secret"

func mainnetRouter(t *testing.T, db *gorm.DB) *routes.Router {
	t.Helper()
	digest := sha256.Sum256([]byte(bootstrapSecret))
	keysJSON := fmt.Sprintf(
		`[{"id":"bootstrap-metrics","project_id":"00000000-0000-0000-0000-000000000009","sha256":"%s","scopes":["admin:metrics"]}]`,
		hex.EncodeToString(digest[:]))
	a := &app.App{
		Config: &config.Config{
			Mode:    config.ModeMainnet,
			APIAuth: config.APIAuthConfig{KeysJSON: keysJSON},
		},
		Chains:       []appchains.Chain{allRouteFixtureChain{}},
		Repositories: &repositories.Repositories{DB: db},
	}
	return newRouter(a, publicapi.NewHandler(nil, config.APICursorConfig{
		KeyID:   "test-v1",
		HMACKey: "a2tra2tra2tra2tra2tra2tra2tra2tra2tra2tra2s",
		TTL:     15 * time.Minute,
	}, config.WebhookConfig{}))
}

func issueKey(t *testing.T, db *gorm.DB, scope apiauth.Scope, limit int) ops.CreateAPIKeyResult {
	t.Helper()
	return issueKeyForProject(t, db, uuid.New(), scope, limit)
}

func issueKeyForProject(t *testing.T, db *gorm.DB, projectID uuid.UUID, scope apiauth.Scope, limit int) ops.CreateAPIKeyResult {
	t.Helper()
	result, err := ops.CreateAPIKey(context.Background(), db, ops.CreateAPIKeyRequest{
		ProjectID: projectID, ProjectName: "HTTP boundary tenant",
		Name: "key " + uuid.NewString()[:8], Scopes: []apiauth.Scope{scope},
		RateLimitPerMin: limit,
		Operator:        "operator@example.test", Reason: "acceptance",
	})
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	return result
}

func issueKeyWithExpiry(t *testing.T, db *gorm.DB, scope apiauth.Scope, lifetime time.Duration) ops.CreateAPIKeyResult {
	t.Helper()
	result, err := ops.CreateAPIKey(context.Background(), db, ops.CreateAPIKeyRequest{
		ProjectID: uuid.New(), ProjectName: "expiring tenant",
		Name: "expiring", Scopes: []apiauth.Scope{scope}, ExpiresIn: lifetime,
		Operator: "operator@example.test", Reason: "acceptance",
	})
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	return result
}

func waitForExpiry(t *testing.T, db *gorm.DB, keyID uuid.UUID) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		var expired []bool
		if err := db.Raw(`SELECT expires_at <= clock_timestamp() FROM api_keys WHERE id = ?`, keyID).
			Scan(&expired).Error; err != nil {
			t.Fatalf("read expiry: %v", err)
		}
		if len(expired) == 1 && expired[0] {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("key never reached its expiry")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func call(t *testing.T, router *routes.Router, method, path, secret string) (int, *httptest.ResponseRecorder) {
	t.Helper()
	request := httptest.NewRequest(method, path, nil)
	request.Header.Set("Authorization", "Bearer "+secret)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	return response.Code, response
}
