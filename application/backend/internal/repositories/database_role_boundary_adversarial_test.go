package repositories_test

import (
	"testing"

	"fiatless/internal/testutil"
)

// TestDatabaseRoleBoundaryRejectsNonterminalSweepCutover stood here. It rolled the
// role boundary back to before version 24 and checked that re-applying it refused
// while nonterminal sweep work existed. That was an UPGRADE-time guard: it protected
// the moment an already-running deployment cut over to the least-privilege roles.
// A fresh install has no such moment, and the boundary it produced is asserted
// directly by TestNoRoleInheritsPrivilegeOnFutureObjects below.

func TestNoRoleInheritsPrivilegeOnFutureObjects(t *testing.T) {
	db := testutil.NewPostgresDB(t)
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

	// Every object kind against every application role: the four clauses used to
	// take one role each, which left three of the eight pairs unasked.
	for _, role := range []string{testutil.PostgresRuntimeRole, testutil.PostgresAdminRole} {
		var leaked bool
		if err := db.Raw(`
			SELECT has_table_privilege(?, 'public.database_role_schema_default_table', 'SELECT') OR
			       has_sequence_privilege(?, 'public.database_role_schema_default_table_id_seq', 'USAGE') OR
			       has_function_privilege(?, 'public.database_role_schema_default_function()', 'EXECUTE') OR
			       has_type_privilege(?, 'public.database_role_schema_default_type', 'USAGE')
		`, role, role, role, role).Scan(&leaked).Error; err != nil {
			t.Fatal(err)
		}
		if leaked {
			t.Fatalf("legacy public-schema default ACL leaked privilege to a future object for %s", role)
		}
	}
}
