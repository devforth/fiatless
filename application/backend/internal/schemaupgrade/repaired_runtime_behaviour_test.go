package schemaupgrade

import (
	"errors"
	"sort"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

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

// TestTheAbsenceProofsAreCallableByRuntimeAndNotVacuous carries forward the one
// property TestPinnedHistoricalUpgradeMatchesFreshInstall asserted that nothing else
// did.
//
// That test replayed the in-place-edited historical migrations and required the
// upgraded database to converge with a fresh install. The convergence half is now
// TestCompactBaselineMatchesTheAuditedStream's job, and the versions it replayed are
// gone. This half is not about any version: it is a live guarantee about the schema a
// fresh install gets, and it was asserted in exactly one place.
//
// Why it matters for money. xrpl_signed_send_is_provably_absent is what the XRPL
// withdrawal lane consults before it signs again. A catalog row proves the function
// exists; it does not prove the RUNTIME role may call it, and a function the runtime
// cannot EXECUTE fails the lane closed at the worst moment. Worse, a function that
// answered TRUE for a withdrawal it knows nothing about would be vacuously permissive
// — it would license re-signing an unrelated withdrawal, which is a double send.
//
// So both halves are asserted here: that runtime can call it at all, and that it says
// FALSE for a withdrawal with no XRPL intent. The second is what makes the first
// non-vacuous.
func TestTheAbsenceProofsAreCallableByRuntimeAndNotVacuous(t *testing.T) {
	t.Cleanup(startPostgres(t))
	db := testutil.NewPostgresDB(t)

	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtimeDB *gorm.DB) {
		// Version 31 gave Solana and Tron the same proof; the lifecycle trigger
		// runs all three as the updating role, so each must be callable.
		for _, family := range []string{"xrpl", "solana", "tron"} {
			var provablyAbsent bool
			// An unknown withdrawal has no intent at all, and the function requires
			// at least one — so FALSE is the correct answer, and getting it back
			// proves the function exists, runs, and is EXECUTE-able as runtime.
			if err := runtimeDB.Raw(`
				SELECT public.` + family + `_signed_send_is_provably_absent(
					'00000000-0000-0000-0000-0000000000ff'::uuid,
					'00000000-0000-0000-0000-0000000000fe'::uuid)`).
				Scan(&provablyAbsent).Error; err != nil {
				t.Fatalf("runtime call of %s_signed_send_is_provably_absent: %v", family, err)
			}
			if provablyAbsent {
				t.Errorf("%s_signed_send_is_provably_absent returned true for a "+
					"withdrawal with no intent; that vacuous true would let an "+
					"unrelated withdrawal be re-signed", family)
			}
		}
	})

	// asset_activation_jobs was dropped by migration 66 and must not come back
	// through the baseline: it was an obsolete queue whose presence made the
	// activation path ambiguous.
	var activationJobsExist bool
	if err := db.Raw(`SELECT to_regclass('public.asset_activation_jobs') IS NOT NULL`).
		Scan(&activationJobsExist).Error; err != nil {
		t.Fatalf("read asset_activation_jobs presence: %v", err)
	}
	if activationJobsExist {
		t.Error("asset_activation_jobs exists in the compact baseline; " +
			"migration 66's removal was lost in the squash")
	}
}

// runtimeVersionQuery is readiness.checkSchema's statement, character for
// character (internal/server/readiness.go). Copied rather than paraphrased: the
// defect version 10 repairs was a permission failure on this exact query, and a
// test that asked a different question could pass while /readyz still 503s.
const runtimeVersionQuery = `SELECT version, dirty FROM public.schema_migrations`

// runtimeUnreadableTables are the public tables fiatless_runtime is DELIBERATELY
// kept out of, and the reason version 10 grants on one relation instead of
// reaching for ALTER DEFAULT PRIVILEGES ... GRANT SELECT ON TABLES, which would
// have opened every table in the schema.
//
// admin_users holds console credentials and admin_roles holds what each console
// role may do (migration 19). A grant that leaked to either would be a worse
// defect than the 503 version 10 repaired, so this list is asserted as an EXACT
// set below rather than table by table: naming them individually proves nothing
// about a third table that also became unreadable, or about one that quietly
// became readable.
//
// admin_roles is here because migration 19 granted it to fiatless_admin alone --
// no backend lane resolves a console permission, and a role table the runtime
// can read is a role table the runtime can be tricked into reading. That
// migration proves the absence of the grant before it commits; this proves it
// stayed absent.
//
// THE FIVE SWEEP TABLES LEFT THIS SET IN VERSION 23, and their departure is the
// fix rather than the leak this guard is looking for. They were listed as "the
// signing and fee-reservation surface the runtime role has no business reading"
// -- but the runtime role IS the sweep lane: docs/adr/0007's plan to run those
// transactions as fiatless_sweep_writer via SET ROLE was never built (nothing
// calls SET ROLE, bootstrap-db-roles.sh REVOKEs the membership, the role is
// NOLOGIN), so withholding them did not move the work to a smaller identity, it
// stopped the work. With the lane switched on it raised `permission denied for
// table evm_sweep_fee_reservations` every ten seconds and no deployment ever
// swept. What still holds is that the runtime cannot ERASE them -- DELETE and
// TRUNCATE stay off, asserted in
// internal/repositories/database_role_boundary_test.go -- and that
// fiatless_admin, the console's identity, still cannot read a signed intent at
// all.
var runtimeUnreadableTables = []string{
	"admin_roles",
	"admin_users",
}

// TestVersionTenLetsRuntimeReadTheSchemaVersionAndNothingElse is the acceptance
// test for migration 10.
//
// THE DEFECT. checkSchema gates its version read on a pg_catalog probe for
// public.schema_migrations, and that probe returns 1 on every database this
// repository provisions, because `migrate up` creates the table before applying
// migration 1. So the branch is always taken, and the SELECT inside it always
// failed: the table is created by golang-migrate with a NULL relacl, no
// migration named it, and bootstrap-db-roles.sh grants the runtime role only
// CONNECT ON DATABASE. 42501 -> logAndFail -> checkFailed -> readinessDegraded
// -> 503, on the endpoint the service healthcheck polls.
//
// It asserts against pg_catalog on a built database rather than against the
// migration's text, and it asserts in both directions, because the two failure
// modes are opposite: too little and readiness stays broken; too much and the
// role boundary runtimeUnreadableTables names is gone.
func TestVersionTenLetsRuntimeReadTheSchemaVersionAndNothingElse(t *testing.T) {
	t.Cleanup(startPostgres(t))
	db := testutil.NewPostgresDB(t)

	// GUARD 1 — the wide catalog dump. Every base table in public, with the
	// privilege system's own answer for the runtime role, so a grant that
	// reached further than one relation shows up as a changed set rather than
	// having to be guessed at in advance.
	readable, unreadable := runtimeTableAccess(t, db)
	if len(readable)+len(unreadable) == 0 {
		t.Fatal("the catalog dump found no public tables at all; every assertion " +
			"below would be comparing empty sets")
	}
	if !containsName(readable, "schema_migrations") {
		t.Errorf("fiatless_runtime cannot SELECT public.schema_migrations; "+
			"migration 10's grant is not on this database. Readable: %d tables, "+
			"unreadable: %v", len(readable), unreadable)
	}

	// GUARD 2 — the anti-leak net. Exactly runtimeUnreadableTables, no more and
	// no fewer. Stated as the list rather than a count, because a count in a
	// comment goes stale the first time the set changes and reads as authority
	// while it does.
	want := append([]string(nil), runtimeUnreadableTables...)
	sort.Strings(want)
	if strings.Join(unreadable, ",") != strings.Join(want, ",") {
		t.Errorf("tables fiatless_runtime cannot read = %v, want %v\n"+
			"A table that left this set has been exposed to the API's role; a table "+
			"that joined it will fail some lane closed at runtime.", unreadable, want)
	}

	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtimeDB *gorm.DB) {
		// GUARD 3 — the behaviour, not the ACL. has_table_privilege answering
		// yes and the query actually running are different claims; this is the
		// one readiness makes.
		type appliedRow struct {
			Version uint64 `gorm:"column:version"`
			Dirty   bool   `gorm:"column:dirty"`
		}
		var applied []appliedRow
		if err := runtimeDB.Raw(runtimeVersionQuery).Scan(&applied).Error; err != nil {
			t.Errorf("readiness's own version query as fiatless_runtime: %v", err)
		}

		// GUARD 4 — SELECT and no more. A runtime that could write this table
		// could stamp it with schemahead.Version and pass the check that exists
		// to catch a half-applied upgrade.
		//
		// The SQLSTATE is named. "The insert was refused" is satisfied by a
		// typo'd table name (42P01) or by a NOT NULL violation (23502), and
		// neither is the privilege boundary this asserts.
		err := runtimeDB.Exec(
			`INSERT INTO public.schema_migrations (version, dirty) VALUES (1, false)`).Error
		requireSQLState(t, err, "42501", "fiatless_runtime INSERT into schema_migrations")

		// GUARD 5 — they are still refused in practice, and refused for the
		// right reason. admin_users stands for the set: a 42501 here proves the
		// relation exists and the privilege system said no, which is exactly
		// what 42P01 from a misspelling would NOT prove.
		err = runtimeDB.Exec(`SELECT id FROM public.admin_users LIMIT 1`).Error
		requireSQLState(t, err, "42501", "fiatless_runtime SELECT from admin_users")
	})
}

// TestVersionTenRollbackTakesTheVersionReadAwayAgain drives the down migration
// on a real database.
//
// A down that silently did nothing would leave the same catalog state as one
// that worked, so this asserts the transition: readable before, refused after,
// and refused with 42501 rather than 42P01 — which is also how it proves the
// rollback did not drop golang-migrate's bookkeeping table on its way out. That
// distinction is the whole reason the down revokes instead of dropping: `migrate`
// is holding schema_migrations open to record the rollback being run.
func TestVersionTenRollbackTakesTheVersionReadAwayAgain(t *testing.T) {
	t.Cleanup(startPostgres(t))
	db := testutil.NewPostgresDB(t)

	// Non-vacuity: without this, a down migration that revoked nothing on a
	// database where the grant had never landed would pass every line below.
	readableBefore, _ := runtimeTableAccess(t, db)
	if !containsName(readableBefore, "schema_migrations") {
		t.Fatal("fiatless_runtime could not read schema_migrations BEFORE the " +
			"rollback, so the revoke below would prove nothing")
	}

	// Only version 10's down. It carries the emptiness guard forward from
	// version 9 because it is the new head, and a fresh clone holds nothing but
	// the seeded default project, which that guard excludes by design.
	if err := db.Exec(testutil.ConcatenatedDownMigrationsFrom(t, 10)).Error; err != nil {
		t.Fatalf("version 10 rollback on a fresh install: %v", err)
	}

	if _, unreadable := runtimeTableAccess(t, db); !containsName(unreadable, "schema_migrations") {
		t.Error("fiatless_runtime still holds SELECT on public.schema_migrations " +
			"after version 10's rollback")
	}

	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtimeDB *gorm.DB) {
		err := runtimeDB.Exec(runtimeVersionQuery).Error
		requireSQLState(t, err, "42501", "readiness's version query after the rollback")
	})
}

// runtimeTableAccess splits every base table in public by whether the runtime
// role may SELECT it, asking the privilege system rather than parsing relacl —
// a privilege can arrive by grant, by role membership or through PUBLIC, and
// only has_table_privilege sees all three.
//
// Base tables only ('r' and partitioned 'p'). Views carry their own grant
// surface and the deliberate exclusions are all tables, so widening the
// relkind list would mix a different question into the same set comparison.
func runtimeTableAccess(t *testing.T, db *gorm.DB) (readable, unreadable []string) {
	t.Helper()

	type tableAccess struct {
		Name     string `gorm:"column:name"`
		Readable bool   `gorm:"column:readable"`
	}
	var tables []tableAccess
	if err := db.Raw(`
		SELECT relation.relname AS name,
		       has_table_privilege(?, relation.oid, 'SELECT') AS readable
		  FROM pg_catalog.pg_class AS relation
		  JOIN pg_catalog.pg_namespace AS space ON space.oid = relation.relnamespace
		 WHERE space.nspname = 'public'
		   AND relation.relkind IN ('r', 'p')
		 ORDER BY relation.relname
	`, testutil.PostgresRuntimeRole).Scan(&tables).Error; err != nil {
		t.Fatalf("dump public table access for %s: %v", testutil.PostgresRuntimeRole, err)
	}
	for _, table := range tables {
		if table.Readable {
			readable = append(readable, table.Name)
			continue
		}
		unreadable = append(unreadable, table.Name)
	}
	return readable, unreadable
}

func containsName(names []string, want string) bool {
	for _, name := range names {
		if name == want {
			return true
		}
	}
	return false
}

// requireSQLState fails unless err is a PostgreSQL error carrying exactly the
// expected SQLSTATE. Naming the code is the point: a permission assertion that
// only checks "an error happened" passes on a misspelled relation, which is the
// one way a negative test can be green while testing nothing.
func requireSQLState(t *testing.T, err error, want, operation string) {
	t.Helper()

	if err == nil {
		t.Errorf("%s unexpectedly succeeded, want SQLSTATE %s", operation, want)
		return
	}
	var postgresError *pgconn.PgError
	if !errors.As(err, &postgresError) {
		t.Errorf("%s failed with a non-PostgreSQL error, want SQLSTATE %s: %v",
			operation, want, err)
		return
	}
	if postgresError.Code != want {
		t.Errorf("%s SQLSTATE = %q, want %q: %v",
			operation, postgresError.Code, want, err)
	}
}
