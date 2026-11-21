package testutil

import (
	"os"
	"testing"
)

// Set to 1 by .github/ci/budget-tests.sh, which runs the tests that call Budget one package at a time.
const BudgetTestsEnv = "FIATLESS_BUDGET_TESTS"

// Budget marks a test whose verdict is a wall-clock budget, or that seeds attacker-scale data: its result depends on
// the host's load, so it runs only with FIATLESS_BUDGET_TESTS=1, alone on a quiet host, never in the ordinary suite.
func Budget(t testing.TB) {
	t.Helper()
	if os.Getenv(BudgetTestsEnv) != "1" {
		t.Skip("a budget test: run it alone with " + BudgetTestsEnv + "=1 (.github/ci/budget-tests.sh)")
	}
}
