package main

import (
	"errors"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

// After app.New the log package writes through slog at INFO: a start that fails must still say ERROR.
func TestAStartThatFailsIsLoggedAtError(t *testing.T) {
	admin := testutil.NewPostgresDB(t)
	dsn := strings.Replace(testutil.PostgresRoleDSN(t, admin, testutil.PostgresRuntimeRole),
		"host=localhost ", "host=127.0.0.1 ", 1)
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
	}
	output, err := child.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("the start ended with %v, want exit code 1:\n%s", err, output)
	}
	for _, line := range strings.Split(string(output), "\n") {
		if strings.Contains(line, "Failed to initialize services") {
			if !strings.Contains(line, "level=ERROR") || !strings.Contains(line, "refused the password") {
				t.Fatalf("the failed start is not logged at ERROR with its cause: %s", line)
			}
			return
		}
	}
	t.Fatalf("no line says the start failed:\n%s", output)
}
