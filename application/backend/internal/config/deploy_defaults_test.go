package config_test

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The postgres image's first start runs an init server on the socket alone and stops it under whatever connected:
// every readiness wait asks over TCP, which only the real server answers.
func TestEveryPostgresReadinessWaitAsksOverTCP(t *testing.T) {
	root := filepath.Join("..", "..", "..", "..")
	waits := 0
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && (entry.Name() == "node_modules" || entry.Name() == ".git") {
			return filepath.SkipDir
		}
		if entry.IsDir() || !slices.Contains([]string{".sh", ".yml", ".yaml", ".ts", ".md"}, filepath.Ext(path)) {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for number, line := range strings.Split(string(raw), "\n") {
			if strings.Contains(line, "pg_isready") {
				waits++
				if !regexp.MustCompile(`"?-h"?[ ,]`).MatchString(line) {
					t.Errorf("%s:%d waits on the socket, which the init server answers: %s", path, number+1, line)
				}
			}
		}
		return nil
	})
	if err != nil || waits < 4 {
		t.Fatalf("found %d readiness waits (%v); the walk no longer reaches the scripts", waits, err)
	}
}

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
			"first boot mint one into a private file instead", match[1])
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
	// AdminForth reads a configured header whole, so an appending terminator's X-Forwarded-For is client-chosen.
	if !strings.Contains(strings.ReplaceAll(reference, "\n# ", " "),
		"Never X-Forwarded-For: AdminForth takes the configured header's whole value") {
		t.Error("production.env.reference no longer warns never to name X-Forwarded-For")
	}
}

// A NAME_FILE setting or sslrootcert names /run/secrets/<secret>/<file>: each service must mount its directory.
func TestEachProductionServiceMountsItsSecretsDirectory(t *testing.T) {
	read := func(name string) string {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join("..", "..", "..", "deploy", "production", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	compose, reference := read("compose.yml"), read("production.env.reference")
	for service, secret := range map[string]string{
		"api": "fiatless_api", "admin": "fiatless_admin", "migrate": "fiatless_migrate", "migrate-down": "fiatless_migrate",
	} {
		block := regexp.MustCompile(`(?ms)^  ` + regexp.QuoteMeta(service) + `:\n(.*?)(?:^\S|^  [a-z][a-z0-9-]*:\n|\z)`).
			FindStringSubmatch(compose)
		if block == nil || !regexp.MustCompile(`(?m)^    secrets:\n      - `+secret+`\n`).MatchString(block[1]) {
			t.Errorf("service %s does not mount the %s secrets directory", service, secret)
		}
	}
	for secret, input := range map[string]string{"fiatless_api": "FIATLESS_API_SECRETS_DIR",
		"fiatless_admin": "FIATLESS_ADMIN_SECRETS_DIR", "fiatless_migrate": "FIATLESS_MIGRATE_SECRETS_DIR"} {
		if !regexp.MustCompile(`(?m)^  ` + secret + `:\n    file: \$\{` + input + `:\?[^}]+\}$`).MatchString(compose) {
			t.Errorf("the %s secret is not the required input %s", secret, input)
		}
		if !regexp.MustCompile(`(?m)^` + input + `=$`).MatchString(reference) {
			t.Errorf("production.env.reference does not declare %s", input)
		}
	}
}

// Lives here, not in the admin suite: the admin image build copies no example file.
func TestTheConsoleRefusesTheSessionSecretItsExampleFileShips(t *testing.T) {
	console := filepath.Join("..", "..", "..", "frontend", "admin-app")
	example, err := os.ReadFile(filepath.Join(console, ".env.local.example"))
	if err != nil {
		t.Fatal(err)
	}
	admission, err := os.ReadFile(filepath.Join(console, "runtimeAdmission.ts"))
	if err != nil {
		t.Fatal(err)
	}
	shipped := regexp.MustCompile(`(?m)^ADMINFORTH_SECRET=(.+)$`).FindSubmatch(example)
	refused := regexp.MustCompile(`EXAMPLE_SESSION_SECRET = "([^"]+)"`).FindSubmatch(admission)
	if shipped == nil || refused == nil || string(shipped[1]) != string(refused[1]) {
		t.Fatalf("the example ships ADMINFORTH_SECRET %q, the console refuses %q outside development", shipped, refused)
	}
}
