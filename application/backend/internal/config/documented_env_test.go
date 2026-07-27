package config_test

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// prefixComposedEnvNames are the struct tags that are NOT whole variable names.
//
// The config loader composes some structs under a prefix, so the tag holds only
// the suffix: DatabaseConfig's `HOST` is read as DATABASE_HOST, and so on.
// Listing them explicitly is what lets the check below be exact rather than
// heuristic — a new undocumented variable fails the test, and a genuinely
// prefixed one is added here with the reader that owns it.
var prefixComposedEnvNames = map[string]string{
	"ADMISSION_TIMEOUT":       "canonical runtime blocks (EVM_/TRON_/SOLANA_/XRPL_/BITCOIN_CANONICAL_*)",
	"ALLOW_PRIVATE_ENDPOINTS": "canonical runtime blocks",
	"ALLOW_PRIVATE_RPC":       "DYNAMIC_EVM_*",
	"DSN":                     "DATABASE_*",
	"HMAC_KEY":                "API_CURSOR_*",
	"HOST":                    "DATABASE_*",
	"INDEXER_PROFILES_JSON":   "DYNAMIC_EVM_*",
	"KEY_ID":                  "WEBHOOK_SIGNING_*",
	"KEYS_JSON":               "API_AUTH_*",
	"LEASE_DURATION":          "canonical runtime and worker blocks",
	"MAX_NETWORKS":            "DYNAMIC_EVM_*",
	"NAME":                    "DATABASE_*",
	"NODE_PROFILES_JSON":      "DYNAMIC_EVM_*",
	"PASSWORD":                "DATABASE_*",
	"PORT":                    "DATABASE_* (and the standalone PORT)",
	"REQUEST_TIMEOUT":         "canonical runtime blocks",
	"SIGNER_PROFILES_JSON":    "DYNAMIC_EVM_*",
	"SIGNING_KEY":             "WEBHOOK_*",
	"SSLMODE":                 "DATABASE_*",
	"TIMEZONE":                "DATABASE_*",
	"TTL":                     "IDEMPOTENCY_*",
	"USER":                    "DATABASE_*",
}

// TestEveryEnvironmentVariableIsDocumented keeps .env.example honest.
//
// A knob the code reads and the example file never mentions is invisible: an
// operator cannot tune what they cannot see, and the value they get is whatever
// the default happened to be. Five had already drifted out of the file by the
// time this was written, including the poll interval of a recovery loop that
// decides when a parked withdrawal may be requeued.
func TestEveryEnvironmentVariableIsDocumented(t *testing.T) {
	documented, err := os.ReadFile(filepath.Join("..", "..", "..", "..", ".env.example"))
	if err != nil {
		t.Fatalf("read .env.example: %v", err)
	}
	documentedNames := map[string]struct{}{}
	for _, match := range regexp.MustCompile(`(?m)^#?\s*([A-Z0-9_]+)=`).
		FindAllStringSubmatch(string(documented), -1) {
		documentedNames[match[1]] = struct{}{}
	}

	tagPattern := regexp.MustCompile(`env:"([A-Z0-9_]+)`)
	var missing []string
	seen := map[string]struct{}{}
	err = filepath.Walk(filepath.Join("..", ".."), func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(path, ".go") ||
			strings.HasSuffix(path, "_test.go") {
			return err
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, match := range tagPattern.FindAllStringSubmatch(string(source), -1) {
			name := match[1]
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			if _, prefixed := prefixComposedEnvNames[name]; prefixed {
				continue
			}
			if _, ok := documentedNames[name]; !ok {
				missing = append(missing, name+" ("+path+")")
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk the backend sources: %v", err)
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		t.Fatalf("read by the code but absent from .env.example:\n  %s",
			strings.Join(missing, "\n  "))
	}

	// The allowlist must not outlive its entries either: a name that is no
	// longer read anywhere is a stale exemption hiding the next real one.
	var stale []string
	for name := range prefixComposedEnvNames {
		if _, ok := seen[name]; !ok {
			stale = append(stale, name)
		}
	}
	if len(stale) > 0 {
		sort.Strings(stale)
		t.Fatalf("prefixComposedEnvNames lists names nothing reads any more: %s",
			strings.Join(stale, ", "))
	}
}
