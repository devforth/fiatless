package schemarules

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

func TestNoRoleInheritsPrivilegeOnFutureObjects(t *testing.T) {
	t.Parallel()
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
		t.Fatalf("the role bootstrap retained %d PUBLIC database ACLs", retainedPublicDatabaseACLs)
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
		t.Fatalf("the role bootstrap retained %d unsafe public-schema default ACL grants", unsafeDefaults)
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
