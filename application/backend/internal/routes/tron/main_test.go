package tron

import (
	"fmt"
	"os"
	"testing"

	"fiatless/internal/testutil"
)

// TestMain boots a single shared Postgres container for the whole Tron test
// binary. Individual tests clone their own isolated database from it via
// testutil.NewPostgresDB, so the container starts (and migrations run) once.
func TestMain(m *testing.M) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to start shared postgres: %v\n", err)
		os.Exit(1)
	}

	code := m.Run()
	cleanup()
	os.Exit(code)
}
