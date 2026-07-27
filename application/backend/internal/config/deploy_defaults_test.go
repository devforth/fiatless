package config_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestComposeShipsNoDefaultAdminPassword guards the deploy defaults from the
// repository, where the compose file actually lives.
//
// The stack once paired ADMINFORTH_BOOTSTRAP_EMAIL=admin@fiatless.local with
// ADMINFORTH_BOOTSTRAP_PASSWORD=local-development-admin-change-me, and
// bootstrapAdmin.ts rejects a password containing the email's local part — so
// the documented `docker compose up` could never create an administrator at
// all. An empty default is what makes first boot mint and reveal one instead.
//
// This assertion cannot live in the admin app's own test suite: that suite runs
// inside the admin image build, where the compose file is not present.
func TestComposeShipsNoDefaultAdminPassword(t *testing.T) {
	path := filepath.Join("..", "..", "..", "deploy", "local", "compose.yml")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the shipped compose file: %v", err)
	}
	compose := string(raw)

	match := regexp.MustCompile(
		`ADMINFORTH_BOOTSTRAP_PASSWORD:\s*\$\{ADMINFORTH_BOOTSTRAP_PASSWORD:-([^}]*)\}`,
	).FindStringSubmatch(compose)
	if match == nil {
		t.Fatal("compose no longer declares ADMINFORTH_BOOTSTRAP_PASSWORD")
	}
	if strings.TrimSpace(match[1]) != "" {
		t.Fatalf("compose ships a default admin password %q; an empty value makes "+
			"first boot mint and reveal one instead", match[1])
	}
}
