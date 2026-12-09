package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// After app.New the log package writes through slog at INFO: a start that fails must still say ERROR, as a JSON
// line on stdout on testnet too.
func TestAStartThatFailsIsLoggedAtError(t *testing.T) {
	admin := testutil.NewPostgresDB(t)
	dsn := testutil.PostgresVerifiedRoleDSN(t, admin, testutil.PostgresRuntimeRole)
	// A refused password ends the start at once, after the logger is set up.
	refused := regexp.MustCompile(`password=\S+`).ReplaceAllString(dsn, "password=refused-on-purpose")
	if refused == dsn {
		t.Fatalf("the test DSN names no password: %s", dsn)
	}
	child := exec.Command(os.Args[0])
	child.Env = []string{
		childEnv + "=1",
		"PATH=" + os.Getenv("PATH"),
		"DATABASE_DSN=" + refused,
		"MODE=testnet",
		"PORT=0",
		"API_AUTH_KEYS_JSON=" + apiKeys(),
		"WEBHOOK_SIGNING_KEY=" + strings.Repeat("A", 43),
	}
	var stdout, stderr bytes.Buffer
	child.Stdout, child.Stderr = &stdout, &stderr
	err := child.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("the start ended with %v, want exit code 1:\n%s%s", err, &stdout, &stderr)
	}
	for _, line := range strings.Split(stdout.String(), "\n") {
		var entry struct{ Level, Msg, Error string }
		if json.Unmarshal([]byte(line), &entry) == nil && entry.Msg == "Failed to initialize services" {
			if entry.Level != "ERROR" || !strings.Contains(entry.Error, "refused the password") {
				t.Fatalf("the failed start is not logged at ERROR with its cause: %s", line)
			}
			return
		}
	}
	t.Fatalf("no JSON line on stdout says the start failed:\nstdout:\n%s\nstderr:\n%s", &stdout, &stderr)
}
