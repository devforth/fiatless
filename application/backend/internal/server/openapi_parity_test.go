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

	"fiatless/internal/apiauth"
	"fiatless/internal/app"
	"fiatless/internal/config"
	"fiatless/internal/routes/publicapi"

	"gopkg.in/yaml.v3"
)

const openAPIPath = "../../../../docs/openapi/fiatless-v1.yaml"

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

// Walks the mainnet router, which mounts exactly the documented contract, so no allowlist is needed.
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

// Parity alone would accept a sweep route added on both sides; this says which side is right.
func TestOpenAPIKeepsMerchantSweepControlOutOfV1(t *testing.T) {
	for key := range openAPIOperations(t) {
		if strings.Contains(strings.ToLower(key), "sweep") {
			t.Errorf("%s exposes merchant sweep control at %s; it is deferred from v1",
				openAPIPath, key)
		}
	}
	for key := range mainnetRuntimeOperations(t) {
		if strings.Contains(strings.ToLower(key), "sweep") {
			t.Errorf("the mainnet router mounts merchant sweep control at %s; it is deferred from v1", key)
		}
	}
}

func mainnetRuntimeOperations(t *testing.T) map[string]string {
	t.Helper()
	digest := sha256.Sum256([]byte("openapi-parity-secret"))
	keysJSON := fmt.Sprintf(
		`[{"id":"parity","sha256":"%s","scopes":["ledger:read"]}]`,
		hex.EncodeToString(digest[:]))
	a := &app.App{
		Config: &config.Config{
			Mode:    config.ModeMainnet,
			APIAuth: config.APIAuthConfig{KeysJSON: keysJSON},
		},
	}
	router := newRouter(a, publicapi.NewHandler(nil, config.WebhookConfig{}))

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
