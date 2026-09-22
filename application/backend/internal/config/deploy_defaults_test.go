package config_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Lives here, not in the admin suite: the admin image build has no compose file.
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
