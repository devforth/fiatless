package schemaupgrade

import (
	"testing"

	"fiatless/internal/testutil"
)

// A trigger function declared SECURITY INVOKER runs with the privileges of
// whoever caused the write. If it calls another function, the WRITER needs
// EXECUTE on that callee -- not the function's owner. Nothing in the language
// says so and nothing in the type system checks it: the failure is a 42501 at
// the moment a lane writes a row, behind a suite that is green because every
// test writes as fiatless_schema_owner, which owns everything.
//
// Migration 24 exists because of exactly this: two helpers carried EXECUTE for
// a capability role that nothing could assume, so the lane that actually runs
// -- fiatless_runtime -- could not call them.
//
// The pairs are derived from the catalog rather than listed, so a helper
// extracted out of a trigger body next year is covered on the day it is
// written.
func TestEveryInvokerTriggerHelperIsExecutableByItsWriters(t *testing.T) {
	t.Cleanup(startPostgres(t))
	db := testutil.NewPostgresDB(t)

	type gap struct {
		Caller string `gorm:"column:caller"`
		Callee string `gorm:"column:callee"`
		Table  string `gorm:"column:on_table"`
		Role   string `gorm:"column:rolname"`
	}
	const query = `
		WITH fns AS (
		    SELECT p.oid, p.proname, p.prosecdef, pg_get_functiondef(p.oid) AS def
		      FROM pg_proc AS p
		      JOIN pg_namespace AS n ON n.oid = p.pronamespace
		     WHERE n.nspname = 'public' AND p.prokind = 'f'
		), pairs AS (
		    SELECT caller.oid AS caller_oid, caller.proname AS caller,
		           callee.oid AS callee_oid, callee.proname AS callee
		      FROM fns AS caller
		      JOIN fns AS callee ON callee.oid <> caller.oid
		     WHERE NOT caller.prosecdef
		       AND caller.def ~ ('\m' || callee.proname || '\s*\(')
		)
		SELECT p.caller, p.callee, t.relname AS on_table, r.rolname
		  FROM pairs AS p
		  JOIN pg_trigger AS tg ON tg.tgfoid = p.caller_oid AND NOT tg.tgisinternal
		  JOIN pg_class AS t ON t.oid = tg.tgrelid
		  CROSS JOIN pg_roles AS r
		 WHERE r.rolname IN ('fiatless_runtime', 'fiatless_admin')
		   AND (has_table_privilege(r.oid, t.oid, 'INSERT')
		        OR has_table_privilege(r.oid, t.oid, 'UPDATE'))
		   AND NOT has_function_privilege(r.oid, p.callee_oid, 'EXECUTE')
		 ORDER BY 1, 2, 4`

	var gaps []gap
	if err := db.Raw(query).Scan(&gaps).Error; err != nil {
		t.Fatalf("derive invoker-rights pairs: %v", err)
	}
	for _, g := range gaps {
		t.Errorf("%s writes %s, whose trigger %s calls %s, and %s has no EXECUTE on it: "+
			"that write raises SQLSTATE 42501 on a deployment while this suite, "+
			"which writes as the schema owner, stays green",
			g.Role, g.Table, g.Caller, g.Callee, g.Role)
	}

	// The query joins four catalogs and could match nothing for a reason that
	// has nothing to do with privilege -- a renamed column, a changed prokind.
	// Count the pairs it found at all: if the derivation breaks, the test above
	// passes vacuously.
	var pairs int64
	if err := db.Raw(`
		WITH fns AS (
		    SELECT p.oid, p.proname, p.prosecdef, pg_get_functiondef(p.oid) AS def
		      FROM pg_proc AS p
		      JOIN pg_namespace AS n ON n.oid = p.pronamespace
		     WHERE n.nspname = 'public' AND p.prokind = 'f'
		)
		SELECT count(*)
		  FROM fns AS caller
		  JOIN fns AS callee ON callee.oid <> caller.oid
		 WHERE NOT caller.prosecdef
		   AND caller.def ~ ('\m' || callee.proname || '\s*\(')
	`).Scan(&pairs).Error; err != nil {
		t.Fatalf("count invoker-rights pairs: %v", err)
	}
	if pairs < 8 {
		t.Fatalf("the derivation found %d invoker-rights caller/callee pairs; "+
			"it found 10 when this test was written, so it is no longer deriving "+
			"anything and the assertion above is vacuous", pairs)
	}
}
