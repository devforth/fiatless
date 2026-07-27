package repositories_test

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"fiatless/internal/testutil"
)

func TestDatabaseRoleBoundaryRejectsNonterminalSweepCutover(t *testing.T) {
	fixture := newNativePlanMigrationFixture(t)
	disableSweepFixture(t, fixture.db, fixture.asset)
	testutil.ApplyDownMigrationsFrom(t, fixture.db, 24)

	databaseRoleRequireSQLState(t,
		fixture.db.Exec(databaseRoleMigration24Up(t)).Error,
		"55000", "migration 24 cutover with nonterminal sweep work",
	)
}

func TestDatabaseRoleBoundaryRemovesLegacyPerSchemaDefaultACLs(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	testutil.ApplyDownMigrationsFrom(t, db, 24)
	if err := db.Exec(`
		DO $do$
		BEGIN
			EXECUTE format(
				'GRANT CONNECT, TEMPORARY ON DATABASE %I TO PUBLIC',
				current_database()
			);
		END;
		$do$;
	`).Error; err != nil {
		t.Fatalf("seed legacy PUBLIC database ACL: %v", err)
	}

	for _, statement := range []string{
		"ALTER DEFAULT PRIVILEGES FOR ROLE fiatless_schema_owner IN SCHEMA public GRANT SELECT ON TABLES TO fiatless_runtime",
		"ALTER DEFAULT PRIVILEGES FOR ROLE fiatless_schema_owner IN SCHEMA public GRANT USAGE ON SEQUENCES TO fiatless_admin",
		"ALTER DEFAULT PRIVILEGES FOR ROLE fiatless_schema_owner IN SCHEMA public GRANT EXECUTE ON FUNCTIONS TO PUBLIC",
		"ALTER DEFAULT PRIVILEGES FOR ROLE fiatless_schema_owner IN SCHEMA public GRANT USAGE ON TYPES TO fiatless_sweep_writer",
	} {
		if err := db.Exec(statement).Error; err != nil {
			t.Fatalf("seed legacy per-schema default ACL %q: %v", statement, err)
		}
	}
	var seededPublicDatabaseACL bool
	if err := db.Raw(`
		SELECT EXISTS (
		           SELECT 1
		             FROM aclexplode(database.datacl) AS acl
		            WHERE acl.grantee = 0 AND acl.privilege_type = 'CONNECT'
		       ) AND EXISTS (
		           SELECT 1
		             FROM aclexplode(database.datacl) AS acl
		            WHERE acl.grantee = 0 AND acl.privilege_type = 'TEMPORARY'
		       )
		  FROM pg_database AS database
		 WHERE database.datname = current_database()
	`).Scan(&seededPublicDatabaseACL).Error; err != nil {
		t.Fatal(err)
	}
	if !seededPublicDatabaseACL {
		t.Fatal("legacy PUBLIC database ACL precondition was not established")
	}

	testutil.ApplyUpMigrationsFrom(t, db, 24)

	var retainedPublicDatabaseACLs int64
	if err := db.Raw(`
		SELECT count(*)
		  FROM pg_database AS database
		 CROSS JOIN LATERAL aclexplode(database.datacl) AS acl
		 WHERE database.datname = current_database()
		   AND acl.grantee = 0
		   AND acl.privilege_type IN ('CONNECT', 'TEMPORARY')
	`).Scan(&retainedPublicDatabaseACLs).Error; err != nil {
		t.Fatal(err)
	}
	if retainedPublicDatabaseACLs != 0 {
		t.Fatalf("migration 24 retained %d PUBLIC database ACLs", retainedPublicDatabaseACLs)
	}

	var unsafeDefaults int64
	if err := db.Raw(`
		SELECT count(*)
		  FROM pg_default_acl AS defaults
		  JOIN pg_namespace AS namespace ON namespace.oid = defaults.defaclnamespace
		 CROSS JOIN LATERAL aclexplode(defaults.defaclacl) AS acl
		  LEFT JOIN pg_roles AS grantee ON grantee.oid = acl.grantee
		 WHERE namespace.nspname = 'public'
		   AND (acl.grantee = 0 OR grantee.rolname IN ?)
	`, []string{
		testutil.PostgresRuntimeRole,
		testutil.PostgresAdminRole,
		testutil.PostgresSweepWriter,
	}).Scan(&unsafeDefaults).Error; err != nil {
		t.Fatal(err)
	}
	if unsafeDefaults != 0 {
		t.Fatalf("migration 24 retained %d unsafe public-schema default ACL grants", unsafeDefaults)
	}

	for _, statement := range []string{
		"CREATE TABLE public.database_role_schema_default_table (id BIGSERIAL PRIMARY KEY)",
		"CREATE FUNCTION public.database_role_schema_default_function() RETURNS integer LANGUAGE sql AS 'SELECT 1'",
		"CREATE TYPE public.database_role_schema_default_type AS ENUM ('value')",
	} {
		if err := db.Exec(statement).Error; err != nil {
			t.Fatalf("create future object after default ACL hardening %q: %v", statement, err)
		}
	}

	var leaked bool
	if err := db.Raw(`
		SELECT has_table_privilege(?, 'public.database_role_schema_default_table', 'SELECT') OR
		       has_sequence_privilege(?, 'public.database_role_schema_default_table_id_seq', 'USAGE') OR
		       has_function_privilege(?, 'public.database_role_schema_default_function()', 'EXECUTE') OR
		       has_type_privilege(?, 'public.database_role_schema_default_type', 'USAGE')
	`,
		testutil.PostgresRuntimeRole,
		testutil.PostgresAdminRole,
		testutil.PostgresRuntimeRole,
		testutil.PostgresSweepWriter,
	).Scan(&leaked).Error; err != nil {
		t.Fatal(err)
	}
	if leaked {
		t.Fatal("legacy public-schema default ACL leaked privilege to a future object")
	}
}

func databaseRoleMigration24Up(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate database role boundary test file")
	}
	raw, err := os.ReadFile(filepath.Join(
		filepath.Dir(file), "..", "..", "migrations", "24_database_role_boundary.up.sql",
	))
	if err != nil {
		t.Fatalf("read migration 24 up: %v", err)
	}
	return string(raw)
}
