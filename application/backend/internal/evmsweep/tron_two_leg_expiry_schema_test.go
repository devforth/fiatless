package evmsweep

import (
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

// These ask pg_catalog what the LIVE function body is, rather than reading the
// migration file back.
//
// The difference has cost real time on this schema: every one of these guards is
// installed with CREATE OR REPLACE FUNCTION, so the file that "obviously" defines
// a rule may not be the definition in force — a later migration that restated the
// function without the rule deletes it with no error anywhere, and a text search
// of the migrations directory finds the deleted version and reports success.
func liveFunctionBody(t *testing.T, name string) string {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	var body struct {
		Definition string `gorm:"column:definition"`
	}
	if err := db.Raw(`
		SELECT pg_get_functiondef(pg_proc.oid) AS definition
		  FROM pg_catalog.pg_proc AS pg_proc
		  JOIN pg_catalog.pg_namespace AS pg_namespace
		    ON pg_namespace.oid = pg_proc.pronamespace
		 WHERE pg_namespace.nspname = 'public' AND pg_proc.proname = ?
	`, name).Scan(&body).Error; err != nil || body.Definition == "" {
		t.Fatalf("read the live definition of %s: %q err=%v", name, body.Definition, err)
	}
	return body.Definition
}

// TestATwoLegSweepMayEndWhenItsSecondLegExpiresUnsent pins migration 81 against
// the live schema.
//
// The expired-unsent exit skips the item and releases the hold. Before migration
// 81 the parked-parent barrier demanded that a leg in 'settled' sit beside an
// item in ('reserved','settled') and a hold in ('active','consumed'), so a
// SETTLED gas top-up whose token leg expired unsent could not be terminalised at
// all: the hold stayed active, migration 61 refused to complete the session, and
// no second session could open for that asset. One wedged TRC-20 item stopped
// the whole asset being swept, silently.
func TestATwoLegSweepMayEndWhenItsSecondLegExpiresUnsent(t *testing.T) {
	body := liveFunctionBody(t, "assert_evm_sweep_execution_parent_consistency")

	// The new arm, in the live definition: a settled leg beside a skipped item
	// and a hold released for a sibling that expired unsent.
	for _, fragment := range []string{
		"item.status = 'skipped'",
		"reservation.release_reason_code =",
		"'expired_without_inclusion'",
		"sibling.status = 'expired_unsent'",
		"sibling.id <> execution.id",
	} {
		if !strings.Contains(body, fragment) {
			t.Fatalf("the live parent barrier is missing %q; migration 81 is not in force", fragment)
		}
	}

	// And the arm did not become a blanket permission. The settled leg's ordinary
	// requirement must still be there, or the widening would have deleted the
	// guard it was meant to extend.
	for _, fragment := range []string{
		"item.status IN ('reserved','settled')",
		"reservation.status IN ('active','consumed')",
		"EVM sweep fee hold is consumed exactly when every planned leg has charged its fee",
	} {
		if !strings.Contains(body, fragment) {
			t.Fatalf("migration 81 dropped %q while restating the function", fragment)
		}
	}
}

// TestTheExpiredUnsentExitAdmitsMoreThanNativePlans is the query half of the
// same change.
//
// claimExpiredUnsentCandidate refused every ERC-20-plan execution outright
// (`native_plan_id IS NOT NULL AND erc20_plan_id IS NULL`), which is what left a
// two-leg TRC-20 hold with no exit. The predicate is now per-leg: the expiring
// leg must be the last one on its hold. A test that only proved the query parses
// would pass on either version, so this asserts the SQL text the store issues
// really no longer carries the family filter — and the parse test in
// tron_sql_schema_test.go proves the replacement runs.
func TestTheExpiredUnsentExitAdmitsMoreThanNativePlans(t *testing.T) {
	source := expiredUnsentCandidateSQL()
	if strings.Contains(source, "execution.native_plan_id IS NOT NULL") ||
		strings.Contains(source, "execution.erc20_plan_id IS NULL") {
		t.Fatal("the expired-unsent exit still refuses every two-leg plan by family")
	}
	for _, fragment := range []string{
		"sibling.fee_reservation_id = execution.fee_reservation_id",
		"sibling.id <> execution.id",
		"sibling.status <> 'settled'",
	} {
		if !strings.Contains(source, fragment) {
			t.Fatalf("the expired-unsent exit does not require %q", fragment)
		}
	}
}
