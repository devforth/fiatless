package testutil

import "testing"

func TestABudgetTestRunsOnlyWhenItsOwnRunAsksForIt(t *testing.T) {
	for _, value := range []string{"", "0", "true", "yes"} {
		t.Setenv(BudgetTestsEnv, value)
		ran := false
		t.Run("ordinary suite", func(t *testing.T) {
			Budget(t)
			ran = true
		})
		if ran {
			t.Errorf("%s=%q ran a budget test", BudgetTestsEnv, value)
		}
	}
	t.Setenv(BudgetTestsEnv, "1")
	ran := false
	t.Run("budget run", func(t *testing.T) {
		Budget(t)
		ran = true
	})
	if !ran {
		t.Errorf("%s=1 skipped a budget test", BudgetTestsEnv)
	}
}
