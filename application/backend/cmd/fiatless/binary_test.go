package main

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

// One run of the binary as an operator starts it; a server run is stopped once until is in its output.
func runFiatless(t *testing.T, env []string, until string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], args...)
	// Every network needs a webhook key; a test without one sends it empty, as exec keeps a name's last value.
	child.Env = append([]string{childEnv + "=1", "PATH=" + os.Getenv("PATH"),
		"WEBHOOK_SIGNING_KEY=" + strings.Repeat("A", 43)}, env...)
	output := &lockedBuffer{}
	child.Stdout, child.Stderr = output, output
	if err := child.Start(); err != nil {
		t.Fatalf("start the process: %v", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- child.Wait() }()
	for {
		select {
		case err := <-exited:
			return output.String(), err
		case <-time.After(20 * time.Millisecond):
		}
		if until != "" && strings.Contains(output.String(), until) {
			_ = child.Process.Kill()
			<-exited
			return output.String(), nil
		}
	}
}

func runtimeDSN(t *testing.T, admin *gorm.DB) string {
	t.Helper()
	return "DATABASE_DSN=" + testutil.PostgresVerifiedRoleDSN(t, admin, testutil.PostgresRuntimeRole)
}
