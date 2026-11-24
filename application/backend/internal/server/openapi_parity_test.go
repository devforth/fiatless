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
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"fiatless/internal/apiauth"
	"fiatless/internal/app"
	"fiatless/internal/config"
	"fiatless/internal/repositories"
	"fiatless/internal/routes/publicapi"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gopkg.in/yaml.v3"
)

const (
	openAPIPath     = "../../api/fiatless-v1.yaml"
	operatorAPIPath = "../../api/fiatless-operator.yaml"
)

// The two files from the backend directory, as testutil loads them.
var paritySpecFiles = []string{"api/fiatless-v1.yaml", "api/fiatless-operator.yaml"}

var parityModes = []config.Mode{config.ModeMainnet, config.ModeTestnet}

type openAPIDocument struct {
	Servers []struct {
		URL string `yaml:"url"`
	} `yaml:"servers"`
	Paths map[string]map[string]struct {
		Scopes      []string `yaml:"x-required-scopes"`
		TestnetOnly bool     `yaml:"x-testnet-only"`
	} `yaml:"paths"`
}

type documentedOperation struct {
	file, scopes string
	testnetOnly  bool
}

// Each route either router mounts is documented once, with its scopes; each documented operation is mounted on both
// routers, or on the testnet one alone when it is x-testnet-only.
func TestRuntimeAndOpenAPIAgree(t *testing.T) {
	documented := documentedOperations(t)
	mounted := map[config.Mode]map[string]string{}
	for _, mode := range parityModes {
		mounted[mode] = runtimeOperations(t, mode)
		for key, scopes := range mounted[mode] {
			operation, ok := documented[key]
			switch {
			case !ok:
				t.Errorf("the %s router mounts %s, which neither %s nor %s documents", mode, key, openAPIPath, operatorAPIPath)
			case operation.scopes != scopes:
				t.Errorf("route %s requires scopes [%s] but %s documents [%s]", key, scopes, operation.file, operation.scopes)
			}
		}
	}
	for key, operation := range documented {
		_, onMainnet := mounted[config.ModeMainnet][key]
		_, onTestnet := mounted[config.ModeTestnet][key]
		switch {
		case !onTestnet:
			t.Errorf("%s documents %s but the testnet router does not mount it", operation.file, key)
		case operation.testnetOnly && onMainnet:
			t.Errorf("%s marks %s x-testnet-only but the mainnet router mounts it", operation.file, key)
		case !operation.testnetOnly && !onMainnet:
			t.Errorf("%s documents %s for both modes but the mainnet router does not mount it", operation.file, key)
		}
	}
}

// Sweeping moves customers' deposits: every sweep operation, documented or mounted, needs admin:sweep and no merchant
// scope.
func TestEverySweepOperationNeedsAdminSweepAndNoMerchantScope(t *testing.T) {
	sweeps := map[string]string{}
	for key, operation := range documentedOperations(t) {
		if strings.Contains(strings.ToLower(key), "sweep") {
			sweeps[operation.file+" documents "+key] = operation.scopes
		}
	}
	for _, mode := range parityModes {
		for key, scopes := range runtimeOperations(t, mode) {
			if strings.Contains(strings.ToLower(key), "sweep") {
				sweeps[fmt.Sprintf("the %s router mounts %s", mode, key)] = scopes
			}
		}
	}
	for where, scopes := range sweeps {
		list := strings.Split(scopes, ",")
		if !slices.Contains(list, string(apiauth.ScopeAdminSweep)) {
			t.Errorf("%s under [%s], without admin:sweep", where, scopes)
		}
		for _, scope := range list {
			if !strings.HasPrefix(scope, "admin:") {
				t.Errorf("%s under the merchant scope %s", where, scope)
			}
		}
	}
	if len(sweeps) == 0 {
		t.Fatal("found no sweep operation; the walk proved nothing")
	}
}

// Both files' operations by "METHOD /api/v1/path". The merchant file holds what a merchant key calls in both modes,
// the operator file everything else.
func documentedOperations(t *testing.T) map[string]documentedOperation {
	t.Helper()
	operations := make(map[string]documentedOperation)
	for _, file := range []string{openAPIPath, operatorAPIPath} {
		for key, operation := range fileOperations(t, file) {
			if earlier, twice := operations[key]; twice {
				t.Errorf("%s documents %s, which %s documents too", file, key, earlier.file)
			}
			operator := operation.testnetOnly || strings.Contains(operation.scopes, "admin:")
			switch {
			case operator && file == openAPIPath:
				t.Errorf("%s documents %s, an admin-scoped or testnet-only call; it belongs in %s", file, key, operatorAPIPath)
			case !operator && file == operatorAPIPath:
				t.Errorf("%s documents %s, which a merchant key calls in both modes; it belongs in %s", file, key, openAPIPath)
			}
			operations[key] = operation
		}
	}
	return operations
}

func fileOperations(t *testing.T, file string) map[string]documentedOperation {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("read %s: %v", filepath.Clean(file), err)
	}
	var document openAPIDocument
	if err := yaml.Unmarshal(raw, &document); err != nil {
		t.Fatalf("parse %s: %v", file, err)
	}
	if len(document.Servers) != 1 {
		t.Fatalf("%s: expected exactly one server prefix, got %d", file, len(document.Servers))
	}
	prefix := strings.TrimSuffix(document.Servers[0].URL, "/")
	operations := make(map[string]documentedOperation)
	for path, methods := range document.Paths {
		for method, operation := range methods {
			if len(operation.Scopes) == 0 {
				t.Errorf("%s: %s %s declares no x-required-scopes", file, method, path)
				continue
			}
			operations[strings.ToUpper(method)+" "+prefix+path] = documentedOperation{
				file: file, scopes: joinScopes(toScopes(operation.Scopes)), testnetOnly: operation.TestnetOnly,
			}
		}
	}
	if len(operations) == 0 {
		t.Fatalf("parsed no operations from %s; the parity comparison would be vacuous", file)
	}
	return operations
}

// Every /api/v1 route the mode's router mounts, with the scopes its policy requires.
func runtimeOperations(t *testing.T, mode config.Mode) map[string]string {
	t.Helper()
	digest := sha256.Sum256([]byte("openapi-parity-secret"))
	keysJSON := fmt.Sprintf(`[{"id":"parity","sha256":"%s","scopes":["ledger:read"]}]`, hex.EncodeToString(digest[:]))
	router := newRouter(&app.App{
		Config: &config.Config{Mode: mode, APIAuth: config.APIAuthConfig{KeysJSON: keysJSON}},
	}, publicapi.NewHandler(nil, config.WebhookConfig{}))
	operations := make(map[string]string)
	for _, pattern := range router.Patterns {
		method, path, _ := strings.Cut(pattern, " ")
		if !strings.HasPrefix(path, "/api/v1") {
			continue
		}
		scopes, ok := requiredScopes(method, path)
		if !ok {
			t.Fatalf("registered route has no authorization policy: %s %s", method, path)
		}
		operations[method+" "+path] = joinScopes(scopes)
	}
	if len(operations) == 0 {
		t.Fatalf("the %s router mounts no /api/v1 route; the parity comparison would be vacuous", mode)
	}
	return operations
}

// Every documented 401 and 403, in both files, is the body the spec names, on the router the call is mounted on.
func TestDocumentedAuthErrorsMatchTheSpec(t *testing.T) {
	handler := publicapi.NewHandler(nil, config.WebhookConfig{})
	routers := map[bool]http.Handler{false: parityRouter(handler, config.ModeMainnet), true: parityRouter(handler, config.ModeTestnet)}
	checked := 0
	for _, file := range paritySpecFiles {
		doc := loadParitySpec(t, file)
		for _, operation := range parityOperations(t, doc) {
			// A key without the call's scope.
			forbidden := paritySweepOnlySecret
			if slices.Contains(operation.scopes, string(apiauth.ScopeAdminSweep)) {
				forbidden = parityMerchantSecret
			}
			for _, tc := range []struct{ status, secret string }{{"401", ""}, {"403", forbidden}} {
				request := httptest.NewRequest(operation.method, operation.target, nil)
				if tc.secret != "" {
					request.Header.Set("Authorization", "Bearer "+tc.secret)
				}
				response := httptest.NewRecorder()
				routers[operation.testnetOnly].ServeHTTP(response, request)
				if strconv.Itoa(response.Code) != tc.status {
					t.Errorf("%s: %s: status %d, want %s", file, operation.name, response.Code, tc.status)
					continue
				}
				assertParityBody(t, doc, operation, tc.status, response)
				checked++
			}
		}
	}
	if checked == 0 {
		t.Fatal("checked no documented error; the comparison would be vacuous")
	}
}

// The middleware sends X-Request-ID with every answer, so every documented response declares it.
func TestEveryDocumentedResponseDeclaresTheRequestID(t *testing.T) {
	checked := 0
	for _, file := range paritySpecFiles {
		doc := loadParitySpec(t, file)
		for _, operation := range parityOperations(t, doc) {
			for status, raw := range operation.responses {
				node, _ := raw.(map[string]any)
				resolved, err := doc.Resolve(node)
				if err != nil {
					t.Fatal(err)
				}
				if headers, _ := resolved["headers"].(map[string]any); headers["X-Request-ID"] == nil {
					t.Errorf("%s: %s %s declares no X-Request-ID header", file, operation.name, status)
				}
				checked++
			}
		}
	}
	if checked == 0 {
		t.Fatal("checked no response; the walk proved nothing")
	}
}

// Each file carries the components it shares with the other; a copy edited in one file alone would let them drift.
func TestComponentsBothFilesDefineAreIdentical(t *testing.T) {
	merchant, _ := loadParitySpec(t, paritySpecFiles[0]).Root["components"].(map[string]any)
	operator, _ := loadParitySpec(t, paritySpecFiles[1]).Root["components"].(map[string]any)
	shared := 0
	for kind, entries := range operator {
		ours, _ := entries.(map[string]any)
		theirs, _ := merchant[kind].(map[string]any)
		for name, value := range ours {
			if other, ok := theirs[name]; ok {
				shared++
				if !reflect.DeepEqual(value, other) {
					t.Errorf("components.%s.%s differs between %s and %s", kind, name, paritySpecFiles[0], paritySpecFiles[1])
				}
			}
		}
	}
	if shared == 0 {
		t.Fatal("the files share no component; the comparison proved nothing")
	}
}

// A handler with no store panics on its first read; the recovered 500 must still be the documented envelope.
func TestAPanicOnADocumentedRouteMatchesTheSpec(t *testing.T) {
	doc := loadParitySpec(t, paritySpecFiles[0])
	router := parityRouter(publicapi.NewHandler(nil, config.WebhookConfig{}), config.ModeMainnet)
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
	doc := loadParitySpec(t, paritySpecFiles[0])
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

// One key holding every scope but admin:sweep, and one holding admin:sweep alone.
func parityRouter(handler *publicapi.Handler, mode config.Mode) http.Handler {
	merchant := sha256.Sum256([]byte(parityMerchantSecret))
	sweepOnly := sha256.Sum256([]byte(paritySweepOnlySecret))
	keysJSON := fmt.Sprintf(`[
		{"id":"merchant","sha256":%q,"scopes":["ledger:read","wallets:write","withdrawals:write","webhooks:manage","admin:metrics","admin:chains"]},
		{"id":"sweep","sha256":%q,"scopes":["admin:sweep"]}]`,
		hex.EncodeToString(merchant[:]), hex.EncodeToString(sweepOnly[:]))
	return newRouter(&app.App{Config: &config.Config{
		Mode: mode, APIAuth: config.APIAuthConfig{KeysJSON: keysJSON},
	}}, handler)
}

func loadParitySpec(t *testing.T, file string) testutil.OpenAPIDocument {
	t.Helper()
	doc, err := testutil.LoadOpenAPIDocument(file)
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

type parityOperation struct {
	id, name, method, target string
	scopes                   []string
	testnetOnly              bool
	responses                map[string]any
}

var parityPathParameter = regexp.MustCompile(`\{[^}]+\}`)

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
			testnetOnly, _ := node["x-testnet-only"].(bool)
			declared, _ := node["x-required-scopes"].([]any)
			var scopes []string
			for _, scope := range declared {
				scopes = append(scopes, fmt.Sprint(scope))
			}
			operations = append(operations, parityOperation{
				id: id, name: strings.ToUpper(method) + " " + path, method: strings.ToUpper(method),
				target:      prefix + parityPathParameter.ReplaceAllString(path, "0f9e8d7c-6b5a-4f3e-8d1c-2b3a4c5d6e7f"),
				scopes:      scopes,
				testnetOnly: testnetOnly,
				responses:   responses,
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
