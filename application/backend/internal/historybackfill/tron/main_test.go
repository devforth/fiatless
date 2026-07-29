package tron

import (
	"fmt"
	"os"
	"testing"

	"fiatless/internal/testutil"
)

// TestMain boots the shared Postgres container this package's convergence test
// needs. Every other test here is pure and unaffected.
func TestMain(m *testing.M) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		fmt.Fprintln(os.Stderr, "start shared postgres:", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}
