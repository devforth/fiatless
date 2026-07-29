package repositories_test

import (
	"context"
	"fmt"
	"math/big"
	"sort"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"gorm.io/gorm"
)

var databaseRoleLockTickets = map[string]string{
	"projects":                             "id",
	"blockchains":                          "id",
	"chains":                               "id",
	"chain_assets":                         "id",
	"chain_asset_states":                   "chain_asset_id",
	"chain_runtime_identities":             "blockchain_id",
	"chain_signer_bindings":                "blockchain_id",
	"chain_sync_checkpoints":               "id",
	"deposit_wallets":                      "id",
	"wallets":                              "id",
	"wallet_meta":                          "id",
	"deposit_wallet_requested_assets":      "deposit_wallet_id",
	"confirmation_policy_heads":            "blockchain_id",
	"confirmation_policies":                "id",
	"chain_blocks":                         "id",
	"evm_sweep_balance_observations":       "id",
	"evm_sweep_native_plans":               "id",
	"evm_sweep_erc20_balance_observations": "id",
	"evm_sweep_erc20_plans":                "id",
	"evm_sweep_erc20_plan_legs":            "id",
}

var databaseRoleSweepTables = []string{
	"evm_sweep_sessions",
	"evm_sweep_items",
	"evm_sweep_balance_observations",
	"evm_sweep_native_plans",
	"evm_sweep_erc20_balance_observations",
	"evm_sweep_erc20_plans",
	"evm_sweep_erc20_plan_legs",
}

// databaseRoleAdminReadsAtMigration24 is the console's read surface as
// migration 24 left it. The sticky test rolls back to that migration, so it
// must compare against what was granted THEN, not what later migrations added.
var databaseRoleAdminReadsAtMigration24 = []string{
	"admin_users",
	"blockchains",
	"chain_transactions",
	"chains",
	"coins",
	"confirmation_policy_heads",
	"sweeping_sessions",
	"sweeps",
	"tokens",
	"transactions",
	"wallet_meta",
	"wallet_sync_cursors",
	"wallets",
}

// databaseRoleAdminReads is the current surface: the tables backing the
// AdminForth resources in application/frontend/admin-app/resources. A resource
// added without its grant is a console page that throws, and a grant added
// without its resource widens the console's reach for nothing — this list is
// where the two are held together.
var databaseRoleAdminReads = append(
	append([]string(nil), databaseRoleAdminReadsAtMigration24...),
	// migration 55, operator console
	"audit_events",
	"chain_sync_checkpoints",
	"deposit_wallets",
	"outbound_canonical_reorg_cases",
	"outbound_reconciliation_cases",
	"withdrawals",
	// migration 89, persistent task health — the console shows an operator which
	// loops last succeeded, so the grant is deliberate rather than incidental.
	"task_health",
)

func TestDatabaseRoleBoundaryOwnsSchemaAndHasSafeRoleDefaults(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	type ownedObject struct {
		Kind  string `gorm:"column:kind"`
		Name  string `gorm:"column:name"`
		Owner string `gorm:"column:owner"`
	}
	var objects []ownedObject
	if err := db.Raw(`
		SELECT 'schema' AS kind, namespace.nspname AS name,
		       pg_get_userbyid(namespace.nspowner) AS owner
		  FROM pg_namespace AS namespace
		 WHERE namespace.nspname = 'public'
		UNION ALL
		SELECT 'relation', namespace.nspname || '.' || relation.relname,
		       pg_get_userbyid(relation.relowner)
		  FROM pg_class AS relation
		  JOIN pg_namespace AS namespace ON namespace.oid = relation.relnamespace
		 WHERE namespace.nspname = 'public'
		   AND relation.relkind IN ('r','p','i','I','S','v','m','c','f')
		UNION ALL
		SELECT 'routine', namespace.nspname || '.' || routine.proname || '(' ||
		       pg_get_function_identity_arguments(routine.oid) || ')',
		       pg_get_userbyid(routine.proowner)
		  FROM pg_proc AS routine
		  JOIN pg_namespace AS namespace ON namespace.oid = routine.pronamespace
		 WHERE namespace.nspname = 'public'
		ORDER BY 1, 2
	`).Scan(&objects).Error; err != nil {
		t.Fatal(err)
	}
	if len(objects) == 0 {
		t.Fatal("public schema has no owned objects")
	}
	for _, object := range objects {
		if object.Owner != testutil.PostgresSchemaOwner {
			t.Errorf("%s %s owner = %q, want %q",
				object.Kind, object.Name, object.Owner, testutil.PostgresSchemaOwner)
		}
	}
	var databaseOwner string
	if err := db.Raw(`
		SELECT pg_get_userbyid(datdba)
		  FROM pg_database
		 WHERE datname = current_database()
	`).Scan(&databaseOwner).Error; err != nil {
		t.Fatal(err)
	}
	if databaseOwner != testutil.PostgresSchemaOwner {
		t.Fatalf("database owner = %q, want %q", databaseOwner, testutil.PostgresSchemaOwner)
	}

	type roleAttributes struct {
		Name        string `gorm:"column:rolname"`
		Superuser   bool   `gorm:"column:rolsuper"`
		Inherit     bool   `gorm:"column:rolinherit"`
		CreateRole  bool   `gorm:"column:rolcreaterole"`
		CreateDB    bool   `gorm:"column:rolcreatedb"`
		CanLogin    bool   `gorm:"column:rolcanlogin"`
		Replication bool   `gorm:"column:rolreplication"`
		BypassRLS   bool   `gorm:"column:rolbypassrls"`
	}
	var roles []roleAttributes
	roleNames := []string{
		testutil.PostgresSchemaOwner,
		testutil.PostgresRuntimeRole,
		testutil.PostgresAdminRole,
		testutil.PostgresSweepWriter,
	}
	if err := db.Raw(`
		SELECT rolname, rolsuper, rolinherit, rolcreaterole, rolcreatedb,
		       rolcanlogin, rolreplication, rolbypassrls
		  FROM pg_roles
		 WHERE rolname IN ?
		 ORDER BY rolname
	`, roleNames).Scan(&roles).Error; err != nil {
		t.Fatal(err)
	}
	if len(roles) != len(roleNames) {
		t.Fatalf("loaded %d database roles, want %d", len(roles), len(roleNames))
	}
	for _, role := range roles {
		wantLogin := role.Name != testutil.PostgresSweepWriter
		if role.Superuser || role.Inherit || role.CreateRole || role.CreateDB || role.Replication ||
			role.BypassRLS || role.CanLogin != wantLogin {
			t.Errorf("unsafe attributes for role %s: %+v", role.Name, role)
		}
	}
	var memberships int64
	if err := db.Raw(`
		SELECT count(*)
		  FROM pg_auth_members AS membership
		  JOIN pg_roles AS member_role ON member_role.oid = membership.member
		  JOIN pg_roles AS granted_role ON granted_role.oid = membership.roleid
		 WHERE member_role.rolname IN ? OR granted_role.rolname IN ?
	`, roleNames, roleNames).Scan(&memberships).Error; err != nil {
		t.Fatal(err)
	}
	if memberships != 0 {
		t.Fatalf("application roles participate in %d role memberships", memberships)
	}

	var unsafeDefaults int64
	if err := db.Raw(`
		SELECT count(*)
		  FROM pg_default_acl AS defaults
		 CROSS JOIN LATERAL aclexplode(defaults.defaclacl) AS acl
		  JOIN pg_roles AS owner ON owner.oid = defaults.defaclrole
		  LEFT JOIN pg_roles AS grantee ON grantee.oid = acl.grantee
		 WHERE owner.rolname = ?
		   AND (acl.grantee = 0 OR grantee.rolname IN ?)
	`, testutil.PostgresSchemaOwner, []string{
		testutil.PostgresRuntimeRole,
		testutil.PostgresAdminRole,
		testutil.PostgresSweepWriter,
	}).Scan(&unsafeDefaults).Error; err != nil {
		t.Fatal(err)
	}
	if unsafeDefaults != 0 {
		t.Fatalf("schema owner has %d unsafe PUBLIC/application default ACL entries", unsafeDefaults)
	}
	var hardenedDefaults int64
	if err := db.Raw(`
		SELECT count(*)
		  FROM pg_default_acl AS defaults
		  JOIN pg_roles AS owner ON owner.oid = defaults.defaclrole
		 WHERE owner.rolname = ?
	`, testutil.PostgresSchemaOwner).Scan(&hardenedDefaults).Error; err != nil {
		t.Fatal(err)
	}
	if hardenedDefaults == 0 {
		t.Fatal("schema owner default ACL hardening is absent")
	}

	var publicDatabaseAccess bool
	if err := db.Raw(`
		SELECT database.datacl IS NULL OR EXISTS (
		           SELECT 1
		             FROM aclexplode(database.datacl) AS acl
		            WHERE acl.grantee = 0
		              AND acl.privilege_type IN ('CONNECT', 'TEMPORARY')
		       )
		  FROM pg_database AS database
		 WHERE database.datname = current_database()
	`).Scan(&publicDatabaseAccess).Error; err != nil {
		t.Fatal(err)
	}
	if publicDatabaseAccess {
		t.Fatal("PUBLIC retains database CONNECT or TEMPORARY")
	}

	applicationRoles := []string{
		testutil.PostgresRuntimeRole,
		testutil.PostgresAdminRole,
		testutil.PostgresSweepWriter,
	}
	for _, role := range applicationRoles {
		var access struct {
			Connect      bool `gorm:"column:can_connect"`
			CreateDB     bool `gorm:"column:can_create_database_objects"`
			Temporary    bool `gorm:"column:can_create_temporary_objects"`
			SchemaUsage  bool `gorm:"column:can_use_schema"`
			SchemaCreate bool `gorm:"column:can_create_schema_objects"`
		}
		if err := db.Raw(`
			SELECT has_database_privilege(?, current_database(), 'CONNECT') AS can_connect,
			       has_database_privilege(?, current_database(), 'CREATE') AS can_create_database_objects,
			       has_database_privilege(?, current_database(), 'TEMPORARY') AS can_create_temporary_objects,
			       has_schema_privilege(?, 'public', 'USAGE') AS can_use_schema,
			       has_schema_privilege(?, 'public', 'CREATE') AS can_create_schema_objects
		`, role, role, role, role, role).Scan(&access).Error; err != nil {
			t.Fatal(err)
		}
		if !access.Connect || access.CreateDB || access.Temporary ||
			!access.SchemaUsage || access.SchemaCreate {
			t.Errorf("unsafe database/schema access for role %s: %+v", role, access)
		}
	}

	for _, statement := range []string{
		"CREATE TABLE database_role_future_table (id bigint)",
		"CREATE FUNCTION database_role_future_function() RETURNS integer LANGUAGE sql AS 'SELECT 1'",
		"CREATE TYPE database_role_future_type AS ENUM ('value')",
	} {
		if err := db.Exec(statement).Error; err != nil {
			t.Fatalf("create default-ACL probe: %v", err)
		}
	}
	var publicRoutineExecute int64
	if err := db.Raw(`
		SELECT count(*)
		  FROM pg_proc AS routine
		  JOIN pg_namespace AS namespace ON namespace.oid = routine.pronamespace
		 WHERE namespace.nspname = 'public'
		   AND EXISTS (
		       SELECT 1
		         FROM aclexplode(COALESCE(routine.proacl, acldefault('f', routine.proowner))) AS acl
		        WHERE acl.grantee = 0 AND acl.privilege_type = 'EXECUTE'
		   )
	`).Scan(&publicRoutineExecute).Error; err != nil {
		t.Fatal(err)
	}
	if publicRoutineExecute != 0 {
		t.Fatalf("PUBLIC can execute %d existing public routines", publicRoutineExecute)
	}
	for _, role := range applicationRoles {
		var futureAccess bool
		if err := db.Raw(`
			SELECT has_table_privilege(?, 'public.database_role_future_table', 'SELECT') OR
			       has_table_privilege(?, 'public.database_role_future_table', 'INSERT') OR
			       has_function_privilege(?, 'public.database_role_future_function()', 'EXECUTE') OR
			       has_type_privilege(?, 'public.database_role_future_type', 'USAGE')
		`, role, role, role, role).Scan(&futureAccess).Error; err != nil {
			t.Fatal(err)
		}
		if futureAccess {
			t.Errorf("role %s can use a future owner-created object", role)
		}
	}
}

func TestDatabaseRoleBoundaryEnforcesExactSweepLockTickets(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	tables := make([]string, 0, len(databaseRoleLockTickets))
	for table := range databaseRoleLockTickets {
		tables = append(tables, table)
	}
	sort.Strings(tables)

	for _, table := range tables {
		wantColumn := databaseRoleLockTickets[table]
		gotColumns := databaseRoleUpdateColumns(t, db, testutil.PostgresSweepWriter, table)
		if len(gotColumns) != 1 || gotColumns[0] != wantColumn {
			t.Fatalf("%s writer UPDATE columns = %v, want [%s]", table, gotColumns, wantColumn)
		}
	}

	testutil.WithPostgresRole(t, db, testutil.PostgresSweepWriter, func(writer *gorm.DB) {
		for _, table := range tables {
			column := databaseRoleLockTickets[table]
			if err := writer.Session(&gorm.Session{NewDB: true}).Exec(fmt.Sprintf(
				"SELECT %s FROM %s WHERE false FOR UPDATE", column, table,
			)).Error; err != nil {
				t.Fatalf("writer lock ticket %s.%s: %v", table, column, err)
			}
			err := writer.Session(&gorm.Session{NewDB: true}).Exec(fmt.Sprintf(
				"UPDATE %s SET %s = %s WHERE false", table, column, column,
			)).Error
			databaseRoleRequireSQLState(t, err, "42501", "guarded update "+table)
		}
	})
}

func TestDatabaseRoleBoundarySeparatesRuntimeAdminAndSweepWriter(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	for _, role := range []string{testutil.PostgresRuntimeRole, testutil.PostgresAdminRole} {
		for _, table := range databaseRoleSweepTables {
			if databaseRoleCanMutateTable(t, db, role, table) {
				t.Errorf("role %s can mutate public.%s", role, table)
			}
		}
		testutil.WithPostgresRole(t, db, role, func(roleDB *gorm.DB) {
			for _, table := range databaseRoleSweepTables {
				err := roleDB.Session(&gorm.Session{NewDB: true}).
					Exec("DELETE FROM " + table + " WHERE false").Error
				databaseRoleRequireSQLState(t, err, "42501", role+" delete "+table)
			}
		})
	}

	for _, table := range databaseRoleSweepTables {
		var destructiveAccess bool
		if err := db.Raw(`
			SELECT has_table_privilege(?, 'public.' || ?, 'DELETE') OR
			       has_table_privilege(?, 'public.' || ?, 'TRUNCATE')
		`, testutil.PostgresSweepWriter, table,
			testutil.PostgresSweepWriter, table).Scan(&destructiveAccess).Error; err != nil {
			t.Fatal(err)
		}
		if destructiveAccess {
			t.Errorf("sweep writer has DELETE or TRUNCATE on public.%s", table)
		}
	}
	testutil.WithPostgresRole(t, db, testutil.PostgresSweepWriter, func(writer *gorm.DB) {
		for _, table := range databaseRoleSweepTables {
			for _, operation := range []string{
				"DELETE FROM public." + table + " WHERE false",
				"TRUNCATE public." + table,
			} {
				databaseRoleRequireSQLState(t,
					writer.Session(&gorm.Session{NewDB: true}).Exec(operation).Error,
					"42501", "writer destructive sweep DML")
			}
		}
	})

	for _, operation := range []string{
		"INSERT INTO coins (id, code, name, symbol, is_active) VALUES ('00000000-0000-0000-0000-000000000099', 'acl-denied', 'ACL denied', 'ACL', true)",
		"UPDATE coins SET name = name WHERE false",
		"DELETE FROM coins WHERE false",
		"TRUNCATE admin_users",
	} {
		testutil.WithPostgresRole(t, db, testutil.PostgresSweepWriter, func(writer *gorm.DB) {
			databaseRoleRequireSQLState(t,
				writer.Session(&gorm.Session{NewDB: true}).Exec(operation).Error,
				"42501", "writer unrelated DML")
		})
	}
}

func TestDatabaseRoleBoundaryUsesRealRoleLogins(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	for _, test := range []struct {
		role    string
		allowed string
		denied  string
	}{
		{
			role:    testutil.PostgresRuntimeRole,
			allowed: "SELECT id FROM public.coins WHERE false",
			denied:  "SELECT id FROM public.admin_users WHERE false",
		},
		{
			role:    testutil.PostgresAdminRole,
			allowed: "SELECT id FROM public.admin_users WHERE false",
			denied:  "UPDATE public.coins SET name = name WHERE false",
		},
	} {
		t.Run(test.role, func(t *testing.T) {
			connection, err := pgx.Connect(ctx, testutil.PostgresRoleDSN(t, db, test.role))
			if err != nil {
				t.Fatalf("connect as %s: %v", test.role, err)
			}
			defer connection.Close(context.Background())

			var currentUser, sessionUser string
			if err := connection.QueryRow(ctx, "SELECT current_user, session_user").
				Scan(&currentUser, &sessionUser); err != nil {
				t.Fatal(err)
			}
			if currentUser != test.role || sessionUser != test.role {
				t.Fatalf("real login identities = (%q, %q), want (%q, %q)",
					currentUser, sessionUser, test.role, test.role)
			}
			if _, err := connection.Exec(ctx, test.allowed); err != nil {
				t.Fatalf("%s allowed query: %v", test.role, err)
			}
			_, err = connection.Exec(ctx, test.denied)
			databaseRoleRequireSQLState(t, err, "42501", test.role+" denied query")
		})
	}

	connection, err := pgx.Connect(ctx,
		testutil.PostgresRoleDSN(t, db, testutil.PostgresSweepWriter))
	if err == nil {
		connection.Close(context.Background())
		t.Fatal("fiatless_sweep_writer unexpectedly logged in")
	}
	if code := postgresCode(err); code != "28000" {
		t.Fatalf("sweep writer login SQLSTATE = %q, want 28000: %v", code, err)
	}
}

func TestDatabaseRoleBoundaryMatchesAdminForthResources(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	got := databaseRoleReadableRelations(t, db, testutil.PostgresAdminRole)
	want := append([]string(nil), databaseRoleAdminReads...)
	sort.Strings(want)
	if !databaseRoleEqualStrings(got, want) {
		t.Fatalf("AdminForth readable relations = %v, want %v", got, want)
	}
	// admin_users is the console's CRUD authority; audit_events is INSERT-only
	// (migration 107) so a console mutation can name the human who made it.
	// Nothing else may be written from the console, at all — see
	// admin_console_boundary_test.go for what each of those two actually admits.
	if got := databaseRoleMutableRelations(t, db, testutil.PostgresAdminRole); !databaseRoleEqualStrings(got, []string{"admin_users", "audit_events"}) {
		t.Fatalf("AdminForth mutable relations = %v, want [admin_users audit_events]", got)
	}

	testutil.WithPostgresRole(t, db, testutil.PostgresAdminRole, func(admin *gorm.DB) {
		id := uuid.New()
		if err := admin.Exec(`
			INSERT INTO admin_users (id, email, password_hash, role)
			VALUES (?, ?, 'role-boundary-hash', 'observer')
		`, id, "role-boundary-"+id.String()+"@example.test").Error; err != nil {
			t.Fatalf("AdminForth create user: %v", err)
		}
		if result := admin.Exec("UPDATE admin_users SET role = 'security_admin' WHERE id = ?", id); result.Error != nil || result.RowsAffected != 1 {
			t.Fatalf("AdminForth update user: rows=%d err=%v", result.RowsAffected, result.Error)
		}
		if result := admin.Exec("DELETE FROM admin_users WHERE id = ?", id); result.Error != nil || result.RowsAffected != 1 {
			t.Fatalf("AdminForth delete user: rows=%d err=%v", result.RowsAffected, result.Error)
		}
	})
}

func TestDatabaseRoleBoundaryMigration24IsStickyAndRepeatable(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	assertWriterCanReadSweepSessions := func() {
		t.Helper()
		testutil.WithPostgresRole(t, db, testutil.PostgresSweepWriter, func(writer *gorm.DB) {
			if err := writer.Session(&gorm.Session{NewDB: true}).
				Exec("SELECT id FROM evm_sweep_sessions WHERE false").Error; err != nil {
				t.Fatalf("writer read sweep sessions: %v", err)
			}
		})
	}
	assertWriterCanReadSweepSessions()

	testutil.ApplyDownMigrationsFrom(t, db, 24)

	var owner string
	if err := db.Raw(`
		SELECT pg_get_userbyid(nspowner)
		  FROM pg_namespace
		 WHERE nspname = 'public'
	`).Scan(&owner).Error; err != nil {
		t.Fatal(err)
	}
	if owner != testutil.PostgresSchemaOwner {
		t.Fatalf("sticky down public owner = %q, want %q", owner, testutil.PostgresSchemaOwner)
	}
	if got := databaseRoleReadableRelations(t, db, testutil.PostgresAdminRole); !databaseRoleEqualStrings(got, databaseRoleAdminReadsAtMigration24) {
		t.Fatalf("sticky down changed AdminForth reads: %v", got)
	}
	var writerRelationACLs int64
	if err := db.Raw(`
		SELECT (
			SELECT count(*)
			  FROM pg_class AS relation
			  JOIN pg_namespace AS namespace ON namespace.oid = relation.relnamespace
			 CROSS JOIN LATERAL aclexplode(relation.relacl) AS acl
			  JOIN pg_roles AS grantee ON grantee.oid = acl.grantee
			 WHERE namespace.nspname = 'public'
			   AND relation.relkind IN ('r','p','v','m','f')
			   AND grantee.rolname = ?
		) + (
			SELECT count(*)
			  FROM pg_attribute AS attribute
			  JOIN pg_class AS relation ON relation.oid = attribute.attrelid
			  JOIN pg_namespace AS namespace ON namespace.oid = relation.relnamespace
			 CROSS JOIN LATERAL aclexplode(attribute.attacl) AS acl
			  JOIN pg_roles AS grantee ON grantee.oid = acl.grantee
			 WHERE namespace.nspname = 'public'
			   AND relation.relkind IN ('r','p','v','m','f')
			   AND grantee.rolname = ?
		)
	`, testutil.PostgresSweepWriter, testutil.PostgresSweepWriter).
		Scan(&writerRelationACLs).Error; err != nil {
		t.Fatal(err)
	}
	if writerRelationACLs != 0 {
		t.Fatalf("sticky down retained %d sweep-writer table/column ACL entries", writerRelationACLs)
	}
	var writerBoundary struct {
		SchemaUsage bool `gorm:"column:schema_usage"`
		DBConnect   bool `gorm:"column:database_connect"`
	}
	if err := db.Raw(`
		SELECT has_schema_privilege(?, 'public', 'USAGE') AS schema_usage,
		       has_database_privilege(?, current_database(), 'CONNECT') AS database_connect
	`, testutil.PostgresSweepWriter, testutil.PostgresSweepWriter).
		Scan(&writerBoundary).Error; err != nil {
		t.Fatal(err)
	}
	if writerBoundary.SchemaUsage || writerBoundary.DBConnect {
		t.Fatalf("sticky down retained sweep-writer boundary access: %+v", writerBoundary)
	}
	testutil.WithPostgresRole(t, db, testutil.PostgresSweepWriter, func(writer *gorm.DB) {
		databaseRoleRequireSQLState(t,
			writer.Session(&gorm.Session{NewDB: true}).
				Exec("SELECT id FROM public.evm_sweep_sessions WHERE false").Error,
			"42501", "writer read after migration 24 down")
	})

	testutil.ApplyUpMigrationsFrom(t, db, 24)
	assertWriterCanReadSweepSessions()
	testutil.WithPostgresRole(t, db, testutil.PostgresSweepWriter, func(writer *gorm.DB) {
		databaseRoleRequireSQLState(t,
			writer.Session(&gorm.Session{NewDB: true}).
				Exec("UPDATE projects SET id = id WHERE false").Error,
			"42501", "writer guard after migration 24 reapply")
	})
}

func TestDatabaseRoleBoundaryRunsNativeSweepPlanningAsWriter(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	asset := seedOutboundAssetFixture(t, db)
	wallet := newSweepDepositWallet(t, db, asset)
	ensureSweepFixtureEnabled(t, db, asset)
	var checkpoint models.ChainSyncCheckpoint
	if err := db.Where("blockchain_id = ? AND stream = ?", asset.BlockchainID, "live:evm:canonical:v1").
		Take(&checkpoint).Error; err != nil {
		t.Fatal(err)
	}
	var block models.ChainBlock
	if checkpoint.LastBlockID == nil || db.First(&block, "id = ?", checkpoint.LastBlockID).Error != nil {
		t.Fatal("load role-boundary canonical block")
	}
	policyID := seedNativeObservationPolicy(t, db, asset.BlockchainID)
	confirmedRaw := seedNativeObservationEffect(t, db, asset, wallet, block, policyID, "1")

	testutil.WithPostgresRole(t, db, testutil.PostgresSweepWriter, func(writer *gorm.DB) {
		store, err := evmsweep.NewStore(writer, sweepPolicySet(t, asset))
		if err != nil {
			t.Fatal(err)
		}
		session, err := store.QueueSession(context.Background(), evmsweep.QueueSessionRequest{
			ProjectID: outboundDefaultProjectID, BlockchainID: asset.BlockchainID,
			ChainAssetID: asset.NativeAssetID, RequestToken: uuid.New(),
			CreatedBy: "database-role-boundary-test",
		})
		if err != nil {
			t.Fatalf("writer queue native session: %v", err)
		}
		lease, err := store.ClaimPlanningForNetworks(
			context.Background(), "database-role-writer", time.Minute,
			[]uuid.UUID{asset.BlockchainID},
		)
		if err != nil {
			t.Fatalf("writer claim native session: %v", err)
		}
		page, err := store.AdvancePlanningPage(context.Background(), *lease, 10)
		if err != nil || !page.Completed || page.Enrolled != 1 || page.Skipped != 0 {
			t.Fatalf("writer page native session = %+v err=%v", page, err)
		}
		var item models.EVMSweepItem
		if err := writer.Where("session_id = ?", session.ID).Take(&item).Error; err != nil {
			t.Fatalf("writer load native item: %v", err)
		}
		fixture := nativeObservationFixture{
			db: writer, asset: asset, store: store, item: item, wallet: wallet,
			checkpoint: checkpoint, block: block, policyID: policyID, confirmedRaw: confirmedRaw,
		}
		balanceNode := &fakeNativeBalanceNode{
			chainID: big.NewInt(8453), balance: big.NewInt(2_000_000_000_000_000_000),
			wantHash: common.HexToHash(*block.BlockHash),
		}
		observation, replayed, err := store.ObserveNativeBalance(
			context.Background(), item.ID,
			nativeObservationNetwork(t, fixture, "role-boundary-balance", balanceNode),
		)
		if err != nil || replayed {
			t.Fatalf("writer native observation = %+v replayed=%t err=%v", observation, replayed, err)
		}
		replayedObservation, replayed, err := store.ObserveNativeBalance(
			context.Background(), item.ID,
			nativeObservationNetwork(t, fixture, "role-boundary-replay", balanceNode),
		)
		if err != nil || !replayed || replayedObservation.ID != observation.ID {
			t.Fatalf("writer native observation replay = %+v replayed=%t err=%v",
				replayedObservation, replayed, err)
		}

		planningNode := &fakeNativePlanningNode{
			chainID:     big.NewInt(8453),
			header:      &types.Header{Number: big.NewInt(block.Position)},
			gasEstimate: 21_000,
			gasPrice:    big.NewInt(2),
		}
		plan, replayed, err := store.PlanNativeLeg(
			context.Background(), item.ID, observation.ID,
			nativePlanningNetwork(t, fixture, "role-boundary-fee", planningNode),
		)
		if err != nil || replayed || plan.Outcome != models.EVMSweepNativePlanOutcomeTransfer {
			t.Fatalf("writer native plan = %+v replayed=%t err=%v", plan, replayed, err)
		}
		replayedPlan, replayed, err := store.PlanNativeLeg(
			context.Background(), item.ID, observation.ID,
			nativePlanningNetwork(t, fixture, "role-boundary-fee-replay",
				&fakeNativePlanningNode{chainID: big.NewInt(8453)}),
		)
		if err != nil || !replayed || replayedPlan.ID != plan.ID {
			t.Fatalf("writer native plan replay = %+v replayed=%t err=%v", replayedPlan, replayed, err)
		}
	})
}

func TestDatabaseRoleBoundaryRunsERC20SweepPlanningAsWriter(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	asset := seedOutboundAssetFixture(t, db)
	wallet := newSweepDepositWallet(t, db, asset)
	ensureSweepFixtureEnabled(t, db, asset)
	var checkpoint models.ChainSyncCheckpoint
	if err := db.Where("blockchain_id = ? AND stream = ?", asset.BlockchainID, "live:evm:canonical:v1").
		Take(&checkpoint).Error; err != nil {
		t.Fatal(err)
	}
	var block models.ChainBlock
	if checkpoint.LastBlockID == nil || db.First(&block, "id = ?", checkpoint.LastBlockID).Error != nil {
		t.Fatal("load ERC-20 role-boundary canonical block")
	}
	policyID := seedNativeObservationPolicy(t, db, asset.BlockchainID)
	fixture := erc20ObservationFixture{
		db: db, asset: asset, wallet: wallet,
		checkpoint: checkpoint, block: block, policyID: policyID,
	}
	fixture.confirmedTokenRaw = seedERC20ObservationEffect(
		t, fixture, asset.TokenAssetID, 6, "1500.25", models.ChainEffectKindBalanceDelta,
	)
	fixture.confirmedNativeRaw = seedERC20ObservationEffect(
		t, fixture, asset.NativeAssetID, 18, "0.0000000000002", models.ChainEffectKindBalanceDelta,
	)

	testutil.WithPostgresRole(t, db, testutil.PostgresSweepWriter, func(writer *gorm.DB) {
		store, err := evmsweep.NewStore(writer, sweepPolicySet(t, asset))
		if err != nil {
			t.Fatal(err)
		}
		session, err := store.QueueSession(t.Context(), evmsweep.QueueSessionRequest{
			ProjectID: outboundDefaultProjectID, BlockchainID: asset.BlockchainID,
			ChainAssetID: asset.TokenAssetID, RequestToken: uuid.New(),
			CreatedBy: "database-role-erc20-boundary-test",
		})
		if err != nil {
			t.Fatalf("writer queue ERC-20 session: %v", err)
		}
		lease, err := store.ClaimPlanningForNetworks(
			t.Context(), "database-role-erc20-writer", time.Minute,
			[]uuid.UUID{asset.BlockchainID},
		)
		if err != nil {
			t.Fatalf("writer claim ERC-20 session: %v", err)
		}
		page, err := store.AdvancePlanningPage(t.Context(), *lease, 10)
		if err != nil || !page.Completed || page.Enrolled != 1 || page.Skipped != 0 {
			t.Fatalf("writer page ERC-20 session = %+v err=%v", page, err)
		}
		var item models.EVMSweepItem
		if err := writer.Where("session_id = ?", session.ID).Take(&item).Error; err != nil {
			t.Fatalf("writer load ERC-20 item: %v", err)
		}
		fixture.db, fixture.store, fixture.item = writer, store, item
		balanceNode := &fakeERC20BalanceNode{
			chainID: big.NewInt(8453), tokenBalance: big.NewInt(1_200_000_000),
			nativeBalance: big.NewInt(150_000),
		}
		observation, replayed, err := store.ObserveERC20Balances(
			t.Context(), item.ID,
			erc20ObservationNetwork(t, fixture, "role-boundary-erc20-balance", balanceNode),
		)
		if err != nil || replayed {
			t.Fatalf("writer ERC-20 observation = %+v replayed=%t err=%v",
				observation, replayed, err)
		}
		replayedObservation, replayed, err := store.ObserveERC20Balances(
			t.Context(), item.ID,
			erc20ObservationNetwork(t, fixture, "role-boundary-erc20-replay", balanceNode),
		)
		if err != nil || !replayed || replayedObservation.ID != observation.ID {
			t.Fatalf("writer ERC-20 observation replay = %+v replayed=%t err=%v",
				replayedObservation, replayed, err)
		}

		policy := erc20PlanningPolicy()
		planningNode := &fakeERC20PlanningNode{
			chainID: big.NewInt(8453), headerPosition: observation.BlockPosition,
			gasEstimates: []uint64{65_000}, gasPrice: big.NewInt(2),
		}
		plan, legs, replayed, err := store.PlanERC20Legs(
			t.Context(), item.ID, observation.ID,
			erc20PlanningNetwork(t, fixture, "role-boundary-erc20-fee", planningNode, policy),
		)
		if err != nil || replayed || plan.Outcome != models.EVMSweepERC20PlanOutcomeTransfer ||
			len(legs) != 1 {
			t.Fatalf("writer ERC-20 plan = %+v legs=%d replayed=%t err=%v",
				plan, len(legs), replayed, err)
		}
		replayedPlan, replayedLegs, replayed, err := store.PlanERC20Legs(
			t.Context(), item.ID, observation.ID,
			erc20PlanningNetwork(t, fixture, "role-boundary-erc20-fee-replay",
				&fakeERC20PlanningNode{chainID: big.NewInt(8453)}, policy),
		)
		if err != nil || !replayed || replayedPlan.ID != plan.ID ||
			len(replayedLegs) != 1 || replayedLegs[0].ID != legs[0].ID {
			t.Fatalf("writer ERC-20 plan replay = %+v legs=%d replayed=%t err=%v",
				replayedPlan, len(replayedLegs), replayed, err)
		}
	})
}

func databaseRoleUpdateColumns(t *testing.T, db *gorm.DB, role, table string) []string {
	t.Helper()
	var columns []string
	if err := db.Raw(`
		SELECT attribute.attname
		  FROM pg_class AS relation
		  JOIN pg_namespace AS namespace ON namespace.oid = relation.relnamespace
		  JOIN pg_attribute AS attribute ON attribute.attrelid = relation.oid
		 WHERE namespace.nspname = 'public' AND relation.relname = ?
		   AND attribute.attnum > 0 AND NOT attribute.attisdropped
		   AND has_column_privilege(?, relation.oid, attribute.attnum, 'UPDATE')
		 ORDER BY attribute.attname
	`, table, role).Scan(&columns).Error; err != nil {
		t.Fatal(err)
	}
	return columns
}

func databaseRoleCanMutateTable(t *testing.T, db *gorm.DB, role, table string) bool {
	t.Helper()
	var allowed bool
	if err := db.Raw(`
		SELECT has_table_privilege(?, 'public.' || ?, 'INSERT') OR
		       has_table_privilege(?, 'public.' || ?, 'UPDATE') OR
		       has_table_privilege(?, 'public.' || ?, 'DELETE') OR
		       has_table_privilege(?, 'public.' || ?, 'TRUNCATE') OR
		       has_any_column_privilege(?, 'public.' || ?, 'INSERT') OR
		       has_any_column_privilege(?, 'public.' || ?, 'UPDATE')
	`, role, table, role, table, role, table, role, table, role, table, role, table).
		Scan(&allowed).Error; err != nil {
		t.Fatal(err)
	}
	return allowed
}

func databaseRoleReadableRelations(t *testing.T, db *gorm.DB, role string) []string {
	t.Helper()
	var relations []string
	if err := db.Raw(`
		SELECT relation.relname
		  FROM pg_class AS relation
		  JOIN pg_namespace AS namespace ON namespace.oid = relation.relnamespace
		 WHERE namespace.nspname = 'public'
		   AND relation.relkind IN ('r','p','v','m','f')
		   AND has_table_privilege(?, relation.oid, 'SELECT')
		 ORDER BY relation.relname
	`, role).Scan(&relations).Error; err != nil {
		t.Fatal(err)
	}
	return relations
}

func databaseRoleMutableRelations(t *testing.T, db *gorm.DB, role string) []string {
	t.Helper()
	var relations []string
	if err := db.Raw(`
		SELECT relation.relname
		  FROM pg_class AS relation
		  JOIN pg_namespace AS namespace ON namespace.oid = relation.relnamespace
		 WHERE namespace.nspname = 'public'
		   AND relation.relkind IN ('r','p','v','m','f')
		   AND (
		       has_table_privilege(?, relation.oid, 'INSERT') OR
		       has_table_privilege(?, relation.oid, 'UPDATE') OR
		       has_table_privilege(?, relation.oid, 'DELETE') OR
		       has_table_privilege(?, relation.oid, 'TRUNCATE') OR
		       has_any_column_privilege(?, relation.oid, 'INSERT') OR
		       has_any_column_privilege(?, relation.oid, 'UPDATE')
		   )
		 ORDER BY relation.relname
	`, role, role, role, role, role, role).Scan(&relations).Error; err != nil {
		t.Fatal(err)
	}
	return relations
}

func databaseRoleRequireSQLState(t *testing.T, err error, want, operation string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s unexpectedly succeeded", operation)
	}
	if got := postgresCode(err); got != want {
		t.Fatalf("%s SQLSTATE = %q, want %q: %v", operation, got, want, err)
	}
}

func databaseRoleEqualStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	left = append([]string(nil), left...)
	right = append([]string(nil), right...)
	sort.Strings(left)
	sort.Strings(right)
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}
