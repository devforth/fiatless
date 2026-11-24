package guards

import (
	"testing"

	"fiatless/internal/testutil"
)

func startPostgres(t *testing.T) func() {
	t.Helper()

	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start shared postgres: %v", err)
	}
	return cleanup
}
