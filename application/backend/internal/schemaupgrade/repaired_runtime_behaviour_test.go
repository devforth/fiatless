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

// Runtime must be able to call each proof, and it must answer false for a withdrawal with no intent.
func TestTheAbsenceProofsAreCallableByRuntimeAndNotVacuous(t *testing.T) {
	t.Cleanup(startPostgres(t))
	db := testutil.NewPostgresDB(t)

	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtimeDB *gorm.DB) {
		// The lifecycle trigger runs all three as the updating role.
		for _, family := range []string{"xrpl", "solana", "tron"} {
			var provablyAbsent bool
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

// readiness.checkSchema's statement verbatim: a paraphrase could pass while /readyz still fails.
const runtimeVersionQuery = `SELECT version, dirty FROM public.schema_migrations`

// Exactly the tables fiatless_runtime may not read: console credentials, roles, sign-in sessions and
// assistant transcripts.
var runtimeUnreadableTables = []string{
	"admin_console_sessions",
	"admin_roles",
	"admin_users",
	"agent_sessions",
	"agent_turns",
}

// Both directions: too little and /readyz fails; too much and the console tables leak.
func TestVersionTenLetsRuntimeReadTheSchemaVersionAndNothingElse(t *testing.T) {
	t.Cleanup(startPostgres(t))
	db := testutil.NewPostgresDB(t)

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

	want := append([]string(nil), runtimeUnreadableTables...)
	sort.Strings(want)
	if strings.Join(unreadable, ",") != strings.Join(want, ",") {
		t.Errorf("tables fiatless_runtime cannot read = %v, want %v\n"+
			"A table that left this set has been exposed to the API's role; a table "+
			"that joined it will fail some lane closed at runtime.", unreadable, want)
	}

	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtimeDB *gorm.DB) {
		// The query itself, not just the ACL: has_table_privilege and a successful read are different claims.
		type appliedRow struct {
			Version uint64 `gorm:"column:version"`
			Dirty   bool   `gorm:"column:dirty"`
		}
		var applied []appliedRow
		if err := runtimeDB.Raw(runtimeVersionQuery).Scan(&applied).Error; err != nil {
			t.Errorf("readiness's own version query as fiatless_runtime: %v", err)
		}

		// A writable version table would let the runtime fake a completed upgrade.
		err := runtimeDB.Exec(
			`INSERT INTO public.schema_migrations (version, dirty) VALUES (1, false)`).Error
		requireSQLState(t, err, "42501", "fiatless_runtime INSERT into schema_migrations")

		err = runtimeDB.Exec(`SELECT id FROM public.admin_users LIMIT 1`).Error
		requireSQLState(t, err, "42501", "fiatless_runtime SELECT from admin_users")
	})
}

// The down revokes rather than drops: migrate holds schema_migrations open to record the rollback.
func TestVersionTenRollbackTakesTheVersionReadAwayAgain(t *testing.T) {
	t.Cleanup(startPostgres(t))
	db := testutil.NewPostgresDB(t)

	readableBefore, _ := runtimeTableAccess(t, db)
	if !containsName(readableBefore, "schema_migrations") {
		t.Fatal("fiatless_runtime could not read schema_migrations BEFORE the " +
			"rollback, so the revoke below would prove nothing")
	}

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

// has_table_privilege, not relacl: access can come by grant, role membership or PUBLIC.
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

// The exact SQLSTATE: "an error happened" also passes on a misspelled relation.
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
