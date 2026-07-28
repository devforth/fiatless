package server

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"fiatless/internal/apiauth"
	"fiatless/internal/app"
	appchains "fiatless/internal/app/chains"
	"fiatless/internal/config"
	"fiatless/internal/routes/publicapi"

	"github.com/gorilla/mux"
	"gopkg.in/yaml.v3"
)

// openAPIPath is relative to this package's directory.
const openAPIPath = "../../../../docs/openapi/fiatless-v1.yaml"

// openAPIDocument is the slice of the contract this test compares against: the
// operations, and the scopes each one claims to require.
type openAPIDocument struct {
	Servers []struct {
		URL string `yaml:"url"`
	} `yaml:"servers"`
	Paths map[string]map[string]struct {
		OperationID string   `yaml:"operationId"`
		Scopes      []string `yaml:"x-required-scopes"`
	} `yaml:"paths"`
}

// TestRuntimeAndOpenAPIAgree.
//
// The published contract and the running server drifted apart silently: OpenAPI
// documented a wallet-scoped balance the runtime never computed, and nothing in
// the test suite could notice. Documentation that is only reviewed by humans
// becomes wrong on the first commit nobody re-reads it for.
//
// This test compares three things and fails on any of them:
//
//   - a mounted /api/v1 route with no OpenAPI operation;
//   - an OpenAPI operation with no mounted route;
//   - a route whose required scopes differ from `x-required-scopes`.
//
// It walks the MAINNET router, which mounts only the durable chain-neutral
// contract. That is exactly the surface this document describes — it says so in
// its own preamble — so the legacy testnet-only handlers need no allowlist here
// and cannot be smuggled in behind one.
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

// TestOpenAPIKeepsMerchantSweepControlOutOfV1.
//
// ADR 0003 defers merchant-facing sweep control deliberately: sweeping is an
// internal treasury operation with operator tooling, not a customer API. The
// parity test above would happily "fix" a mismatch in either direction, so this
// states which direction is correct — neither side may add a sweep route and
// call the contract consistent again.
func TestOpenAPIKeepsMerchantSweepControlOutOfV1(t *testing.T) {
	for key := range openAPIOperations(t) {
		if strings.Contains(strings.ToLower(key), "sweep") {
			t.Errorf("%s exposes merchant sweep control at %s; ADR 0003 defers it from v1",
				openAPIPath, key)
		}
	}
	for key := range mainnetRuntimeOperations(t) {
		if strings.Contains(strings.ToLower(key), "sweep") {
			t.Errorf("the mainnet router mounts merchant sweep control at %s; ADR 0003 defers it from v1", key)
		}
	}
}

// mainnetRuntimeOperations maps "METHOD /api/v1/..." to its comma-joined
// required scopes, taken from the real router and the real policy table.
func mainnetRuntimeOperations(t *testing.T) map[string]string {
	t.Helper()
	digest := sha256.Sum256([]byte("openapi-parity-secret"))
	keysJSON := fmt.Sprintf(
		`[{"id":"parity","project_id":"00000000-0000-0000-0000-000000000001","sha256":"%s","scopes":["ledger:read"]}]`,
		hex.EncodeToString(digest[:]))
	a := &app.App{
		Config: &config.Config{
			Mode:    config.ModeMainnet,
			APIAuth: config.APIAuthConfig{KeysJSON: keysJSON},
		},
		Chains: []appchains.Chain{allRouteFixtureChain{}},
	}
	router := newRouter(a, publicapi.NewHandler(nil, config.APICursorConfig{
		KeyID:   "test-v1",
		HMACKey: "a2tra2tra2tra2tra2tra2tra2tra2tra2tra2tra2s",
		TTL:     15 * time.Minute,
	}, config.WebhookConfig{}))

	operations := make(map[string]string)
	if err := router.Walk(func(route *mux.Route, _ *mux.Router, _ []*mux.Route) error {
		path, err := route.GetPathTemplate()
		if err != nil || !strings.HasPrefix(path, "/api/v1") {
			return nil
		}
		methods, err := route.GetMethods()
		if err != nil {
			return nil
		}
		for _, method := range methods {
			scopes, ok := requiredScopes(method, path)
			if !ok {
				return fmt.Errorf("registered route has no authorization policy: %s %s", method, path)
			}
			operations[method+" "+path] = joinScopes(scopes)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(operations) == 0 {
		t.Fatal("walked no /api/v1 routes; the parity comparison would be vacuous")
	}
	return operations
}

// openAPIOperations maps the same key shape, with the server prefix applied so
// the document's `/wallets` becomes the runtime's `/api/v1/wallets`.
func openAPIOperations(t *testing.T) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(openAPIPath)
	if err != nil {
		t.Fatalf("read %s: %v", filepath.Clean(openAPIPath), err)
	}
	var document openAPIDocument
	if err := yaml.Unmarshal(raw, &document); err != nil {
		t.Fatalf("parse %s: %v", openAPIPath, err)
	}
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
			// A misspelled scope needs no separate check: it will not equal the
			// policy's scope string and the comparison reports it.
			key := strings.ToUpper(method) + " " + prefix + path
			operations[key] = joinScopes(toScopes(operation.Scopes))
		}
	}
	if len(operations) == 0 {
		t.Fatal("parsed no OpenAPI operations; the parity comparison would be vacuous")
	}
	return operations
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
