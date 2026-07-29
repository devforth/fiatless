package app

import (
	"fmt"
	"os"
	"testing"

	"fiatless/internal/testutil"
)

// TestMain boots the shared Postgres container the composition-root test needs.
// Every other test in this package is pure and unaffected.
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
