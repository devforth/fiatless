package schemaupgrade

import (
	"sort"
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

// runtimeUnwritableTables are the public tables fiatless_runtime may NOT write,
// and the reason for each. Everything else in the schema it must be able to
// write, because it is the only identity the application has: cmd/fiatless
// connects with the configured DSN and internal/config refuses any DSN whose
// user is not this role.
//
// WHY THIS IS ASSERTED AS THE COMPLEMENT. Two whole lanes shipped dead because a
// GRANT was missing, and the suite stayed green through both, because
// testutil.NewPostgresDB opens every test database as fiatless_schema_owner --
// which owns every table and may do anything. No test exercised a privilege, so
// no test could see the hole.
//
//   - xrpl_supported_issuers had SELECT and no INSERT (version 8), so
//     `fiatless approve-xrpl-issuer` failed with 42501 on every deployment and
//     no XRPL issued currency could be admitted or paid out. Fixed in 22.
//   - fifteen of seventeen evm_sweep_* tables had no INSERT, so the
//     chain-neutral sweep lane raised `permission denied` every ten seconds
//     while /readyz reported the money lane healthy. Fixed in 23.
//
// Enumerating what each lane needs would have missed both, because nobody knew
// to enumerate them. Asking the complement -- "what can the application NOT
// write, and is that deliberate?" -- catches a lane nobody has written yet, on
// the day its table is created.
var runtimeUnwritableTables = map[string]string{
	"admin_users": "console credentials; fiatless_admin owns the console's own tables " +
		"and no backend lane authenticates an operator",
	"admin_roles": "what each console role may do (migration 19); a role table the " +
		"runtime can write is a privilege escalation with extra steps",
	"schema_migrations": "golang-migrate's own bookkeeping, written by the migrate " +
		"container as fiatless_schema_owner before the application starts",
}

// TestRuntimeCanWriteEveryTableItIsNotDeliberatelyKeptOutOf.
//
// Both directions. A table that JOINS the unwritable set is a lane that will
// fail closed at runtime with 42501 and a green suite -- the defect this test
// exists for. A table that LEAVES it is the application's identity reaching
// into the console's, which is the opposite defect and just as deliberate.
func TestRuntimeCanWriteEveryTableItIsNotDeliberatelyKeptOutOf(t *testing.T) {
	t.Cleanup(startPostgres(t))
	db := testutil.NewPostgresDB(t)

	var unwritable []string
	if err := db.Raw(`
		SELECT c.relname
		  FROM pg_class AS c
		  JOIN pg_namespace AS n ON n.oid = c.relnamespace AND n.nspname = 'public'
		 WHERE c.relkind = 'r'
		   AND NOT has_table_privilege('fiatless_runtime', c.oid, 'INSERT')
		 ORDER BY 1
	`).Scan(&unwritable).Error; err != nil {
		t.Fatalf("read table privileges: %v", err)
	}
	if len(unwritable) == 0 {
		t.Fatal("no table is withheld from fiatless_runtime at all, not even admin_users; " +
			"the catalog dump is wrong or a blanket grant has been issued")
	}

	want := make([]string, 0, len(runtimeUnwritableTables))
	for name := range runtimeUnwritableTables {
		want = append(want, name)
	}
	sort.Strings(want)

	if strings.Join(unwritable, ",") != strings.Join(want, ",") {
		t.Errorf("tables fiatless_runtime cannot write = %v, want %v\n"+
			"A table that JOINED this set will fail its lane closed at runtime with "+
			"SQLSTATE 42501 while every test stays green (see the comment above). A "+
			"table that LEFT it has been opened to the application's role; if that is "+
			"intended, delete its entry and say why in the commit.",
			unwritable, want)
	}

	// A reason that is not there is a reason nobody checked.
	for name, reason := range runtimeUnwritableTables {
		if strings.TrimSpace(reason) == "" {
			t.Errorf("%s is withheld from the runtime with no reason recorded", name)
		}
	}
}
