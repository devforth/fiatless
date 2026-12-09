package app

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

func TestMain(m *testing.M) {
	untrust, err := testutil.TrustTestTLS()
	if err != nil {
		fmt.Fprintln(os.Stderr, "trust the test TLS certificate:", err)
		os.Exit(1)
	}
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		untrust()
		fmt.Fprintln(os.Stderr, "start shared postgres:", err)
		os.Exit(1)
	}
	// A start's second attempt at what it left out; its own test lengthens it.
	composeStartRetryDelay = 20 * time.Millisecond
	code := m.Run()
	cleanup()
	untrust()
	os.Exit(code)
}
