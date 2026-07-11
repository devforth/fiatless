package testutil

import (
	"bufio"
	"os"
	"strings"
	"testing"
)

// LoadEnv reads backend/test.env into a map. Tests use deterministic fixture
// values instead of depending on a developer's local runtime environment.
// Blank lines and lines starting with # are skipped.
func LoadEnv(t *testing.T) map[string]string {
	t.Helper()

	f, err := os.Open(testEnvFile(t))
	if err != nil {
		t.Fatalf("open test.env: %v", err)
	}
	defer func() { _ = f.Close() }()

	env := map[string]string{}
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		env[strings.TrimSpace(key)] = strings.TrimSpace(value)
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("read .env: %v", err)
	}
	return env
}

func testEnvFile(t *testing.T) string {
	t.Helper()
	return requirePath(t, backendPath(t, "test.env"), "test env file", false)
}
