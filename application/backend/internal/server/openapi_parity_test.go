package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"fiatless/internal/apiauth"
	"fiatless/internal/app"
	"fiatless/internal/config"
	"fiatless/internal/repositories"
	"fiatless/internal/routes"
	"fiatless/internal/routes/publicapi"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gopkg.in/yaml.v3"
)

const openAPIPath = "../../api/fiatless-v1.yaml"

type openAPIDocument struct {
	Servers []struct {
		URL string `yaml:"url"`
	} `yaml:"servers"`
	Paths map[string]map[string]struct {
		OperationID string              `yaml:"operationId"`
		Scopes      []string            `yaml:"x-required-scopes"`
		Responses   map[string]struct{} `yaml:"responses"`
	} `yaml:"paths"`
	Components struct {
		Responses map[string]struct {
			Headers map[string]struct{} `yaml:"headers"`
		} `yaml:"responses"`
	} `yaml:"components"`
}

// Walks the mainnet router, which mounts exactly the documented contract and the operator's sweep control.
func TestRuntimeAndOpenAPIAgree(t *testing.T) {
	runtime := mainnetRuntimeOperations(t)
	documented := openAPIOperations(t)

	for key, scopes := range runtime {
		documentedScopes, ok := documented[key]
		if !ok {
			t.Errorf("route %s is mounted but absent from %s", key, openAPIPath)
			continue
		}
		if scopes != documentedScopes {
			t.Errorf("route %s requires scopes [%s] but OpenAPI documents [%s]",
				key, scopes, documentedScopes)
		}
	}
	for key := range documented {
		if _, ok := runtime[key]; !ok {
			t.Errorf("%s documents %s but no route is mounted for it", openAPIPath, key)
		}
	}
}

// Parity alone would accept a sweep route added on both sides; this says which side is right. The operator's sweep
// control is mounted in both modes and stays out of the merchant contract.
func TestOpenAPIKeepsMerchantSweepControlOutOfV1(t *testing.T) {
	for key := range openAPIOperations(t) {
		if strings.Contains(strings.ToLower(key), "sweep") {
			t.Errorf("%s exposes merchant sweep control at %s; it is deferred from v1",
				openAPIPath, key)
		}
	}
	operator := 0
	for _, pattern := range mainnetRouter(t).Patterns {
		method, path, _ := strings.Cut(pattern, " ")
		if !strings.Contains(strings.ToLower(path), "sweep") {
			continue
		}
		operator++
		if scopes, _ := requiredScopes(method, path); joinScopes(scopes) != string(apiauth.ScopeAdminSweep) {
			t.Errorf("the mainnet router mounts sweep control at %s under %v; only admin:sweep may reach it",
				pattern, scopes)
		}
	}
	if operator == 0 {
		t.Error("the mainnet router mounts no operator sweep control; the walk above proved nothing")
	}
}

func mainnetRouter(t *testing.T) *routes.Router {
	t.Helper()
	digest := sha256.Sum256([]byte("openapi-parity-secret"))
	keysJSON := fmt.Sprintf(
		`[{"id":"parity","sha256":"%s","scopes":["ledger:read"]}]`,
		hex.EncodeToString(digest[:]))
	return newRouter(&app.App{
		Config: &config.Config{
			Mode:    config.ModeMainnet,
			APIAuth: config.APIAuthConfig{KeysJSON: keysJSON},
		},
	}, publicapi.NewHandler(nil, config.WebhookConfig{}))
}

// The merchant contract the mainnet router mounts: its routes but the operator's sweep control.
func mainnetRuntimeOperations(t *testing.T) map[string]string {
	t.Helper()
	operations := make(map[string]string)
	for _, pattern := range mainnetRouter(t).Patterns {
		method, path, _ := strings.Cut(pattern, " ")
		if !strings.HasPrefix(path, "/api/v1") || strings.HasPrefix(path, "/api/v1/sweeps/") {
			continue
		}
		scopes, ok := requiredScopes(method, path)
		if !ok {
			t.Fatalf("registered route has no authorization policy: %s %s", method, path)
		}
		operations[method+" "+path] = joinScopes(scopes)
	}
	if len(operations) == 0 {
		t.Fatal("walked no /api/v1 routes; the parity comparison would be vacuous")
	}
	return operations
}

func openAPIDocumentFor(t *testing.T) openAPIDocument {
	t.Helper()
	raw, err := os.ReadFile(openAPIPath)
	if err != nil {
		t.Fatalf("read %s: %v", filepath.Clean(openAPIPath), err)
	}
	var document openAPIDocument
	if err := yaml.Unmarshal(raw, &document); err != nil {
		t.Fatalf("parse %s: %v", openAPIPath, err)
	}
	if len(document.Paths) == 0 {
		t.Fatalf("%s documents no operations", openAPIPath)
	}
	return document
}

func openAPIOperations(t *testing.T) map[string]string {
	t.Helper()
	document := openAPIDocumentFor(t)
	if len(document.Servers) != 1 {
		t.Fatalf("expected exactly one server prefix, got %d", len(document.Servers))
	}
	prefix := strings.TrimSuffix(document.Servers[0].URL, "/")

	operations := make(map[string]string)
	for path, methods := range document.Paths {
		for method, operation := range methods {
			if len(operation.Scopes) == 0 {
				t.Errorf("OpenAPI operation %s %s declares no x-required-scopes", method, path)
				continue
			}
			key := strings.ToUpper(method) + " " + prefix + path
			operations[key] = joinScopes(toScopes(operation.Scopes))
		}
	}
	if len(operations) == 0 {
		t.Fatal("parsed no OpenAPI operations; the parity comparison would be vacuous")
	}
	return operations
}

// Every documented 401 and 403 is the envelope the spec names.
func TestDocumentedAuthErrorsMatchTheSpec(t *testing.T) {
	doc := loadParitySpec(t)
	router := parityRouter(publicapi.NewHandler(nil, config.WebhookConfig{}))
	checked := 0
	for _, operation := range parityOperations(t, doc) {
		for _, tc := range []struct{ status, secret string }{{"401", ""}, {"403", paritySweepOnlySecret}} {
			request := httptest.NewRequest(operation.method, operation.target, nil)
			if tc.secret != "" {
				request.Header.Set("Authorization", "Bearer "+tc.secret)
			}
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			if strconv.Itoa(response.Code) != tc.status {
				t.Errorf("%s: status %d, want %s", operation.name, response.Code, tc.status)
				continue
			}
			assertParityBody(t, doc, operation, tc.status, response)
			checked++
		}
	}
	if checked == 0 {
		t.Fatal("checked no documented error; the comparison would be vacuous")
	}
}

// A handler with no store panics on its first read; the recovered 500 must still be the documented envelope.
func TestAPanicOnADocumentedRouteMatchesTheSpec(t *testing.T) {
	doc := loadParitySpec(t)
	router := parityRouter(publicapi.NewHandler(nil, config.WebhookConfig{}))
	for _, operation := range parityOperations(t, doc) {
		if operation.id != "listNetworks" {
			continue
		}
		request := httptest.NewRequest(operation.method, operation.target, nil)
		request.Header.Set("Authorization", "Bearer "+parityMerchantSecret)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Code != http.StatusInternalServerError {
			t.Fatalf("status %d, want 500; body=%s", response.Code, response.Body.String())
		}
		assertParityBody(t, doc, operation, "500", response)
		return
	}
	t.Fatal("the spec has no listNetworks")
}

// The spec's X-Request-ID bounds are the ones the middleware keeps.
func TestTheRequestIDRuleMatchesTheSpec(t *testing.T) {
	doc := loadParitySpec(t)
	components, _ := doc.Root["components"].(map[string]any)
	lookup := func(path ...string) map[string]any {
		node := components
		for _, key := range path {
			node, _ = node[key].(map[string]any)
		}
		if node == nil {
			t.Fatalf("the spec has no components.%s", strings.Join(path, "."))
		}
		return node
	}
	schemas := map[string]map[string]any{
		"parameter":  lookup("parameters", "XRequestID", "schema"),
		"header":     lookup("headers", "XRequestID", "schema"),
		"request_id": lookup("schemas", "ErrorEnvelope", "properties", "request_id"),
	}
	for _, id := range []string{
		"req-1.2_3", "0f9e8d7c-6b5a-4f3e-8d1c-2b3a4c5d6e7f", strings.Repeat("a", 128),
		strings.Repeat("a", 129), "abc def", "abc\r\nX-Injected: 1", "", "ünïcode",
	} {
		for name, schema := range schemas {
			if documented := len(doc.Validate(id, schema, "$")) == 0; documented != validRequestID(id) {
				t.Errorf("%s %q: the spec accepts it %v, the middleware keeps it %v", name, id, documented, validRequestID(id))
			}
		}
	}
}

// Registration is the only call a stub answers; anything else reaches the nil Store and panics.
type registeringStore struct {
	publicapi.Store
	registrations int
}

func (s *registeringStore) RegisterWebhookEndpoint(
	_ context.Context, params repositories.RegisterWebhookEndpointParams,
) (repositories.WebhookEndpointRecord, bool, error) {
	s.registrations++
	now := time.Now().UTC()
	return repositories.WebhookEndpointRecord{
		ID: uuid.MustParse("0b6f3a52-7c1d-4a8e-9f10-2d3c4b5a6e7f"), URL: params.URL, Status: "active",
		SecretVersion: 1, TransactionDetected: true, CreatedAt: now, UpdatedAt: now,
	}, s.registrations == 1, nil
}

// The quickstart registers its endpoint with these blocks; the runner checks the 201 and 200 bodies against the spec.
// Only the 201 carries the secret.
func TestTheRunnerAcceptsARegisteredEndpoint(t *testing.T) {
	digest := sha256.Sum256([]byte(docsExampleKey))
	keys := fmt.Sprintf(`[{"id":"docs","sha256":"%s","scopes":["webhooks:manage"]}]`, hex.EncodeToString(digest[:]))
	webhookConfig := config.WebhookConfig{SigningKey: base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte("k"), 32))}
	router := newRouter(&app.App{Config: &config.Config{
		Mode: config.ModeMainnet, APIAuth: config.APIAuthConfig{KeysJSON: keys}, Webhooks: webhookConfig,
	}}, publicapi.NewHandler(&registeringStore{}, webhookConfig))
	log := &docsExchangeLog{}
	server := httptest.NewServer(log.wrap(router))
	t.Cleanup(server.Close)
	install := docsInstall{url: server.URL, home: t.TempDir(), log: log, allocate: func() error { return nil }}

	block := `<!-- run: registerWebhookEndpoint %d -->
~~~sh
curl -sS "$FIATLESS_URL/api/v1/webhook-endpoints" \
  -H "Authorization: Bearer $FIATLESS_KEY" \
  --json @- <<JSON
{"url": "$WEBHOOK_URL"}
JSON
~~~

~~~json
{
  "id": "0b6f3a52-7c1d-4a8e-9f10-2d3c4b5a6e7f",
  "url": "https://example.com/fiatless/events",
  "description": null,
  "status": "active",
  "secret_version": 1,
  "disabled_reason_code": null,
  "transaction_detected": true,
  "created_at": "2026-09-24T09:00:01Z",
  "updated_at": "2026-09-24T09:00:01Z"%s
}
~~~
`
	page := "# Register\n\n" + fmt.Sprintf(block, http.StatusCreated, `,
  "secret": "whsec_…"`) + "\n" + fmt.Sprintf(block, http.StatusOK, "")
	examples, err := parseDocsExamples("register.md", page)
	if err != nil || len(examples) != 2 {
		t.Fatalf("parse the page: %d examples, err %v", len(examples), err)
	}
	spec := loadDocsSpec(t)
	vars := map[string]string{"FIATLESS_URL": install.url, "FIATLESS_KEY": docsExampleKey, "WEBHOOK_URL": docsWebhookURL}
	for _, example := range examples {
		if err := install.run(spec, example, vars); err != nil {
			t.Fatal(err)
		}
	}
}

const (
	parityMerchantSecret  = "parity-merchant-secret"
	paritySweepOnlySecret = "parity-sweep-only-secret"
)

// Mainnet, with one key holding every documented scope and one holding none of them.
func parityRouter(handler *publicapi.Handler) http.Handler {
	merchant := sha256.Sum256([]byte(parityMerchantSecret))
	sweepOnly := sha256.Sum256([]byte(paritySweepOnlySecret))
	keysJSON := fmt.Sprintf(`[
		{"id":"merchant","sha256":%q,"scopes":["ledger:read","wallets:write","withdrawals:write","webhooks:manage","admin:metrics","admin:chains"]},
		{"id":"sweep","sha256":%q,"scopes":["admin:sweep"]}]`,
		hex.EncodeToString(merchant[:]), hex.EncodeToString(sweepOnly[:]))
	return newRouter(&app.App{Config: &config.Config{
		Mode: config.ModeMainnet, APIAuth: config.APIAuthConfig{KeysJSON: keysJSON},
	}}, handler)
}

func loadParitySpec(t *testing.T) testutil.OpenAPIDocument {
	t.Helper()
	doc, err := testutil.LoadOpenAPIDocument("api/fiatless-v1.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

type parityOperation struct {
	id, name, method, target string
	responses                map[string]any
}

func parityOperations(t *testing.T, doc testutil.OpenAPIDocument) []parityOperation {
	t.Helper()
	servers, _ := doc.Root["servers"].([]any)
	server, _ := servers[0].(map[string]any)
	prefix, _ := server["url"].(string)
	paths, _ := doc.Root["paths"].(map[string]any)
	var operations []parityOperation
	for path, item := range paths {
		methods, _ := item.(map[string]any)
		for method, raw := range methods {
			node, _ := raw.(map[string]any)
			id, _ := node["operationId"].(string)
			responses, _ := node["responses"].(map[string]any)
			operations = append(operations, parityOperation{
				id: id, name: strings.ToUpper(method) + " " + path, method: strings.ToUpper(method),
				target:    prefix + strings.ReplaceAll(path, "{id}", "0f9e8d7c-6b5a-4f3e-8d1c-2b3a4c5d6e7f"),
				responses: responses,
			})
		}
	}
	if len(operations) == 0 {
		t.Fatal("the spec documents no operations")
	}
	sort.Slice(operations, func(i, j int) bool { return operations[i].name < operations[j].name })
	return operations
}

func assertParityBody(t *testing.T, doc testutil.OpenAPIDocument, operation parityOperation, status string, response *httptest.ResponseRecorder) {
	t.Helper()
	documented, ok := operation.responses[status].(map[string]any)
	if !ok {
		t.Errorf("%s answers %s, which the spec does not document", operation.name, status)
		return
	}
	resolved, err := doc.Resolve(documented)
	if err != nil {
		t.Fatal(err)
	}
	content, _ := resolved["content"].(map[string]any)
	media, _ := content["application/json"].(map[string]any)
	schema, _ := media["schema"].(map[string]any)
	if schema == nil {
		t.Errorf("%s %s: the spec documents no JSON body", operation.name, status)
		return
	}
	var body any
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Errorf("%s %s: the body is not JSON: %s", operation.name, status, response.Body.String())
		return
	}
	if problems := doc.Validate(body, schema, "$"); len(problems) > 0 {
		t.Errorf("%s %s: the body breaks the spec:\n%s\n%s", operation.name, status, strings.Join(problems, "\n"), response.Body.String())
	}
}

func toScopes(values []string) []apiauth.Scope {
	scopes := make([]apiauth.Scope, 0, len(values))
	for _, value := range values {
		scopes = append(scopes, apiauth.Scope(value))
	}
	return scopes
}

func joinScopes(scopes []apiauth.Scope) string {
	values := make([]string, 0, len(scopes))
	for _, scope := range scopes {
		values = append(values, string(scope))
	}
	sort.Strings(values)
	return strings.Join(values, ",")
}
