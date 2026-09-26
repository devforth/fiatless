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

// The admin service of a compose file: from its key to the next top-level or service key.
func adminService(t *testing.T, compose string) string {
	t.Helper()
	match := regexp.MustCompile(`(?ms)^  admin:\n(.*?)(?:^\S|^  [a-z][a-z0-9-]*:\n|\z)`).FindStringSubmatch(compose)
	if match == nil {
		t.Fatal("the compose file has no admin service")
	}
	return match[1]
}

// The console reads these two; a name compose does not pass never reaches the container.
func TestTheConsoleSecuritySettingsReachTheAdminContainer(t *testing.T) {
	read := func(parts ...string) string {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(append([]string{"..", "..", "..", "deploy"}, parts...)...))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	local := adminService(t, read("local", "compose.yml"))
	production := adminService(t, read("production", "compose.yml"))
	reference := read("production", "production.env.reference")
	for _, name := range []string{"CONSOLE_CSP_REPORT_ONLY", "ADMINFORTH_CLIENT_IP_HEADER"} {
		if !regexp.MustCompile(`(?m)^\s+` + name + `:\s*\$\{` + name + `:-\}\s*$`).MatchString(local) {
			t.Errorf("the local admin service does not pass %s through", name)
		}
		// Required, never defaulted: unset, the client address falls back to a forgeable X-Forwarded-For.
		if !regexp.MustCompile(`(?m)^\s+` + name + `:\s*\$\{` + name + `:\?[^}]+\}\s*$`).MatchString(production) {
			t.Errorf("the production admin service does not require %s", name)
		}
		if !regexp.MustCompile(`(?m)^` + name + `=`).MatchString(reference) {
			t.Errorf("production.env.reference does not declare %s", name)
		}
	}
	if !strings.Contains(strings.ReplaceAll(reference, "\n# ", " "), "X-Forwarded-For can be spoofed") {
		t.Error("production.env.reference no longer warns that X-Forwarded-For can be spoofed")
	}
}
