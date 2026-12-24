package testutil

import "testing"

// The cleanup skips a kept-row check whose tables a schema lacks, so on the current schema each must run: a renamed
// table would otherwise turn a check off with nothing failing.
func TestEveryKeptRowCheckRunsOnTheCurrentSchema(t *testing.T) {
	NeedsPostgres(t)
	cleanup, err := StartSharedPostgres()
	if err != nil {
		t.Fatal(err)
	}
	// First, so it runs after the database's own cleanup.
	t.Cleanup(cleanup)
	db := NewPostgresDB(t)
	for _, check := range keptRowChecks {
		if present, err := tablesPresent(t.Context(), db, check.tables); err != nil || !present {
			t.Errorf("%q reads %v, which the current schema lacks (%v): the cleanup would skip it", check.marker,
				check.tables, err)
		}
	}
	if present, err := tablesPresent(t.Context(), db, []string{"withdrawals", "no_such_table"}); err != nil || present {
		t.Fatalf("a missing table reads present = %t (%v), want false: the checks above would prove nothing", present, err)
	}
}
