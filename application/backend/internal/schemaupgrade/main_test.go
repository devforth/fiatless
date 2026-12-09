// Package schemaupgrade tests the schema's live rules as the console and the lanes meet them: views, triggers, kept
// totals and grants.
package schemaupgrade

import (
	"fmt"
	"os"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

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
