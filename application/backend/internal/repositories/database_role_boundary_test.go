package repositories_test

import (
	"context"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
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

var databaseRoleSweepTables = []string{
	"evm_sweep_sessions",
	"evm_sweep_items",
	"evm_sweep_balance_observations",
	"evm_sweep_native_plans",
	"evm_sweep_erc20_balance_observations",
	"evm_sweep_erc20_plans",
	"evm_sweep_erc20_plan_legs",
}

var databaseRoleAdminBaselineReads = []string{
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
	"wallets",
}

// Must match the installed grants, including ones with no console resource left.
// Nothing checks it against the console's resources[]: a new resource needs a grant and a line here.
var databaseRoleAdminReads = append(
	append([]string(nil), databaseRoleAdminBaselineReads...),
	"audit_events",
	"chain_sync_checkpoints",
	"deposit_wallets",
	"outbound_canonical_reorg_cases",
	"outbound_reconciliation_cases",
	"withdrawals",
	"task_health",
	"admin_roles",
	// The console's only money read; it has no AdminForth resource, so this line is its only declaration.
	"wallet_asset_balances",
	// Also no AdminForth resource; same boundary as wallet_asset_balances.
	"wallet_transactions",
	// The payments resource; a view, so the console still cannot read chain_effects.
	"customer_payments",
	"market_rate_observations",
	"market_rate_provider_polls",
	// Migration 36: the console lists open treasury incidents and acknowledges them.
	"treasury_incidents",
	// Migration 37: whether treasury funding is counted per network and asset, since when, or why not.
	"treasury_funding_gates",
	"treasury_funding_status",
	// Migration 38: the treasury's XRPL reading, whose reserve the console takes off what can be paid out.
	"xrpl_account_reserves",
	// Migration 40: the treasury's custody reading and the counts made of its gap, which Home listens to.
	"treasury_counts",
	"treasury_custody",
	// Migration 46: console sign-in sessions, which the console also writes and revokes.
	"admin_console_sessions",
	// Migration 48: the console assistant's conversations, written by the console only.
	"agent_sessions",
	"agent_turns",
	// The deposit gaps resource; a view, so the console reads no reading or credit evidence directly.
	"deposit_gaps",
	// Lane items set aside for an operator; no AdminForth resource, Home lists them through a gated route.
	"lane_item_quarantine",
	// Migration 150: a held Tron token's one hold row (ids and a time), so the Payouts page says why its payouts wait.
	"outbound_fee_limit_holds",
	// Migration 160: each network's auto sweep switch, which the network pages show.
	"chain_sweep_switches",
	// Migration 161, the Cases page: undecided arrivals per payment, counted for its badge, and sweep cases for the badge.
	"unrequested_arrivals",
	"unrequested_arrival_incidents",
	"unrequested_arrival_payments",
	"evm_sweep_reconciliation_cases",
	// Migration 161: an asset's coin symbol, a view, so no read needs chain_assets or the legacy tokens; what an address asked for.
	"chain_asset_symbols",
	"deposit_wallet_requested_assets",
	// Migration 161: what moved the money where the ledger counts more at a customer address; a view, no address.
	"deposit_gap_outflows",
	// Migration 162, the Assets page: each asset's network, contract and capabilities; a view, so no read needs
	// chain_assets. The Prices page: each price source's state.
	"chain_asset_deployments",
	"market_rate_source_states",
	// Migration 163: the catalog reads each network's active confirmation rule beside its head, never the merchant API.
	"confirmation_policies",
	// Migration 169: a network's page reads its newest fee limits; the change goes through the api's door.
	"evm_fee_policies",
)

func TestDatabaseRoleBoundaryOwnsSchemaAndHasSafeRoleDefaults(t *testing.T) {
	t.Parallel()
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
		if role.Superuser || role.Inherit || role.CreateRole || role.CreateDB || role.Replication ||
			role.BypassRLS || !role.CanLogin {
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

// The runtime may write the sweep tables but never DELETE or TRUNCATE them; the console may not touch them.
func TestDatabaseRoleBoundarySeparatesRuntimeAndAdmin(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)

	for _, table := range databaseRoleSweepTables {
		if databaseRoleCanMutateTable(t, db, testutil.PostgresAdminRole, table) {
			t.Errorf("role %s can mutate public.%s", testutil.PostgresAdminRole, table)
		}
	}

	for _, table := range databaseRoleSweepTables {
		if !databaseRoleCanMutateTable(t, db, testutil.PostgresRuntimeRole, table) {
			t.Errorf("role %s cannot write public.%s, so the sweep lane cannot run",
				testutil.PostgresRuntimeRole, table)
		}
	}

	for _, role := range []string{testutil.PostgresRuntimeRole, testutil.PostgresAdminRole} {
		testutil.WithPostgresRole(t, db, role, func(roleDB *gorm.DB) {
			for _, table := range databaseRoleSweepTables {
				err := roleDB.Session(&gorm.Session{NewDB: true}).
					Exec("DELETE FROM " + table + " WHERE false").Error
				databaseRoleRequireSQLState(t, err, "42501", role+" delete "+table)
			}
		})
	}

}

func TestDatabaseRoleBoundaryUsesRealRoleLogins(t *testing.T) {
	t.Parallel()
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
}

func TestDatabaseRoleBoundaryMatchesAdminForthResources(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	got := databaseRoleReadableRelations(t, db, testutil.PostgresAdminRole)
	want := append([]string(nil), databaseRoleAdminReads...)
	sort.Strings(want)
	if !databaseRoleEqualStrings(got, want) {
		t.Fatalf("AdminForth readable relations = %v, want %v", got, want)
	}
	// The reviewed console write surface: a new grant must fail here until someone accepts it.
	// treasury_incidents: the three acknowledgement columns only, migration 36; a trigger allows one acknowledgement.
	// admin_console_sessions: console sign-in sessions, migration 46.
	// agent_sessions, agent_turns: the assistant's conversations, migration 48.
	// lane_item_quarantine: DELETE only, the Retry door that returns a set-aside item to its lane.
	if got := databaseRoleMutableRelations(t, db, testutil.PostgresAdminRole); !databaseRoleEqualStrings(got, []string{"admin_console_sessions", "admin_roles", "admin_users", "agent_sessions", "agent_turns", "audit_events", "lane_item_quarantine", "treasury_incidents"}) {
		t.Fatalf("AdminForth mutable relations = %v, want [admin_console_sessions admin_roles admin_users agent_sessions agent_turns audit_events lane_item_quarantine treasury_incidents]", got)
	}

	testutil.WithPostgresRole(t, db, testutil.PostgresAdminRole, func(admin *gorm.DB) {
		if err := admin.Exec(`
			INSERT INTO admin_roles (name, label, permissions)
			VALUES ('boundary_probe', 'Boundary probe', '["wallets:list"]'::jsonb)
		`).Error; err != nil {
			t.Fatalf("AdminForth create role: %v", err)
		}
		id := uuid.New()
		if err := admin.Exec(`
			INSERT INTO admin_users (id, email, password_hash, role)
			VALUES (?, ?, 'role-boundary-hash', 'boundary_probe')
		`, id, "role-boundary-"+id.String()+"@example.test").Error; err != nil {
			t.Fatalf("AdminForth create user: %v", err)
		}
		if result := admin.Exec("UPDATE admin_users SET role = 'security_admin' WHERE id = ?", id); result.Error != nil || result.RowsAffected != 1 {
			t.Fatalf("AdminForth update user: rows=%d err=%v", result.RowsAffected, result.Error)
		}
		if result := admin.Exec(`
			UPDATE admin_roles SET permissions = '["wallets:list","wallets:show"]'::jsonb
			 WHERE name = 'boundary_probe'
		`); result.Error != nil || result.RowsAffected != 1 {
			t.Fatalf("AdminForth edit role: rows=%d err=%v", result.RowsAffected, result.Error)
		}
		if result := admin.Exec("DELETE FROM admin_users WHERE id = ?", id); result.Error != nil || result.RowsAffected != 1 {
			t.Fatalf("AdminForth delete user: rows=%d err=%v", result.RowsAffected, result.Error)
		}
		if result := admin.Exec("DELETE FROM admin_roles WHERE name = 'boundary_probe'"); result.Error != nil || result.RowsAffected != 1 {
			t.Fatalf("AdminForth delete role: rows=%d err=%v", result.RowsAffected, result.Error)
		}
	})
}

// Round 30 F09 and F21: the runtime wrote a row shaped as a person's console decision and held UPDATE and DELETE on the
// append-only trail, which only its trigger stopped; the console could read every wallet's raw history cursor.
func TestDatabaseRoleBoundaryKeepsTheConsoleNamespaceAndTheTrailToTheirWriters(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	write := func(as *gorm.DB, action string) error {
		return as.Session(&gorm.Session{NewDB: true}).Exec(`
			INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
			VALUES (?, 'admin_user', 'owner@example.com', ?, 'blockchain', 'boundary', '{}', clock_timestamp())`,
			uuid.New(), action).Error
	}
	// The test's own connection is the schema owner's.
	insert := func(role, action string) error {
		if role == testutil.PostgresSchemaOwner {
			return write(db, action)
		}
		var err error
		testutil.WithPostgresRole(t, db, role, func(roleDB *gorm.DB) { err = write(roleDB, action) })
		return err
	}
	for _, action := range []string{"admin_console.treasury.count", "ADMIN_CONSOLE.treasury.count", "admin_console"} {
		requireConsoleRefusal(t, insert(testutil.PostgresRuntimeRole, action), "42501",
			"the runtime may not record admin_console.* actions", "the runtime recording "+action)
	}
	// Controls: the runtime's own actions, the console's, and the schema owner's fixtures still write.
	for _, write := range []struct{ role, action string }{
		{testutil.PostgresRuntimeRole, "withdrawal.failed_by_operator"},
		{testutil.PostgresAdminRole, "admin_console.treasury.count"},
		{testutil.PostgresSchemaOwner, "admin_console.treasury.count"},
	} {
		if err := insert(write.role, write.action); err != nil {
			t.Fatalf("%s recording %s: %v", write.role, write.action, err)
		}
	}

	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		for _, statement := range []string{
			"UPDATE audit_events SET actor_id = 'someone-else' WHERE false",
			"DELETE FROM audit_events WHERE false",
		} {
			requireConsoleRefusal(t, runtime.Session(&gorm.Session{NewDB: true}).Exec(statement).Error,
				"42501", "permission denied for table audit_events", "the runtime: "+statement)
		}
	})
	testutil.WithPostgresRole(t, db, testutil.PostgresAdminRole, func(admin *gorm.DB) {
		requireConsoleRefusal(t, admin.Session(&gorm.Session{NewDB: true}).
			Exec("SELECT count(*) FROM wallet_sync_cursors").Error,
			"42501", "permission denied for table wallet_sync_cursors", "the console reading the history cursors")
	})
}

// Round 30 R30-SECACC-01: the console's enrolment statement, as twoFactor.ts holds it, run as the console's login. It
// fills only an empty slot, under the password the sign-in started with, spending its code, beside its own audit row.
func TestDatabaseRoleBoundaryLetsTheConsoleEnrolOnlyIntoAnEmptySlot(t *testing.T) {
	t.Parallel()
	source, err := os.ReadFile(filepath.Join("..", "..", "..", "frontend", "admin-app", "twoFactor.ts"))
	if err != nil {
		t.Fatal(err)
	}
	statement := regexp.MustCompile("(?s)\nexport const ENROL_SQL = `([^`]*)`;").FindSubmatch(source)
	if statement == nil {
		t.Fatal("twoFactor.ts no longer holds ENROL_SQL as a literal")
	}
	db := testutil.NewPostgresDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	console, err := pgx.Connect(ctx, testutil.PostgresRoleDSN(t, db, testutil.PostgresAdminRole))
	if err != nil {
		t.Fatal(err)
	}
	defer console.Close(context.Background())

	account := func(secret *string, lastStep *int64) uuid.UUID {
		id := uuid.New()
		if err := db.Exec(`INSERT INTO admin_users (id, email, password_hash, role, twofa_secret, twofa_last_step)
			VALUES (?, ?, 'hash-one', 'security_admin', ?, ?)`, id, id.String()+"@example.com", secret, lastStep).Error; err != nil {
			t.Fatal(err)
		}
		return id
	}
	enrol := func(id uuid.UUID, secret string, step int64, hash string) int {
		rows, err := console.Query(ctx, string(statement[1]), id.String(), secret, step, hash, uuid.NewString())
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		enrolled := 0
		for rows.Next() {
			enrolled++
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("enrol %s: %v", id, err)
		}
		return enrolled
	}
	state := func(id uuid.UUID) string {
		var got string
		if err := db.Raw(`SELECT coalesce(twofa_secret, '-') || '/' || coalesce(twofa_last_step::text, '-') || '/' ||
			(SELECT count(*) FROM audit_events WHERE target_id = ?::text AND action = 'admin_console.admin_users.twofa_enrolled'
			    AND actor_type = 'admin_user' AND actor_id = ?::text || '@example.com'
			    AND metadata = '{"actor_role": "security_admin"}' AND occurred_at IS NOT NULL)
			FROM admin_users WHERE id = ?`, id, id, id).Scan(&got).Error; err != nil {
			t.Fatal(err)
		}
		return got
	}

	empty := account(nil, nil)
	if got := enrol(empty, "SECRETONE", 100, "hash-one"); got != 1 || state(empty) != "SECRETONE/100/1" {
		t.Fatalf("an empty slot: %d rows, state %s, want 1 and SECRETONE/100/1", got, state(empty))
	}
	if got := enrol(empty, "SECRETTWO", 101, "hash-one"); got != 0 || state(empty) != "SECRETONE/100/1" {
		t.Fatalf("a factor on record was replaced: %d rows, state %s", got, state(empty))
	}
	renamed := account(nil, nil)
	if got := enrol(renamed, "SECRETONE", 100, "hash-before"); got != 0 || state(renamed) != "-/-/0" {
		t.Fatalf("a sign-in begun under another password enrolled: %d rows, state %s", got, state(renamed))
	}
	spent := int64(100)
	replayed := account(nil, &spent)
	if got := enrol(replayed, "SECRETONE", 100, "hash-one"); got != 0 || state(replayed) != "-/100/0" {
		t.Fatalf("a spent code enrolled: %d rows, state %s", got, state(replayed))
	}
}

func TestDatabaseRoleBoundaryRunsNativeSweepPlanningAsTheRuntimeRole(t *testing.T) {
	t.Parallel()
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

	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := evmsweep.NewStore(runtime, sweepPolicySet(t, asset))
		if err != nil {
			t.Fatal(err)
		}
		session, err := store.QueueSession(context.Background(), evmsweep.QueueSessionRequest{
			BlockchainID: asset.BlockchainID,
			ChainAssetID: asset.NativeAssetID, RequestToken: uuid.New(),
			CreatedBy: "database-role-boundary-test",
		})
		if err != nil {
			t.Fatalf("runtime queue native session: %v", err)
		}
		lease, err := store.ClaimPlanningForNetworks(
			context.Background(), "database-role-runtime", time.Minute,
			[]uuid.UUID{asset.BlockchainID},
		)
		if err != nil {
			t.Fatalf("runtime claim native session: %v", err)
		}
		page, err := store.AdvancePlanningPage(context.Background(), *lease, 10)
		if err != nil || !page.Completed || page.Enrolled != 1 || page.Skipped != 0 {
			t.Fatalf("runtime page native session = %+v err=%v", page, err)
		}
		var item models.EVMSweepItem
		if err := runtime.Where("session_id = ?", session.ID).Take(&item).Error; err != nil {
			t.Fatalf("runtime load native item: %v", err)
		}
		fixture := nativeObservationFixture{
			db: runtime, asset: asset, store: store, item: item, wallet: wallet,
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
			t.Fatalf("runtime native observation = %+v replayed=%t err=%v", observation, replayed, err)
		}
		replayedObservation, replayed, err := store.ObserveNativeBalance(
			context.Background(), item.ID,
			nativeObservationNetwork(t, fixture, "role-boundary-replay", balanceNode),
		)
		if err != nil || !replayed || replayedObservation.ID != observation.ID {
			t.Fatalf("runtime native observation replay = %+v replayed=%t err=%v",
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
			t.Fatalf("runtime native plan = %+v replayed=%t err=%v", plan, replayed, err)
		}
		replayedPlan, replayed, err := store.PlanNativeLeg(
			context.Background(), item.ID, observation.ID,
			nativePlanningNetwork(t, fixture, "role-boundary-fee-replay",
				&fakeNativePlanningNode{chainID: big.NewInt(8453)}),
		)
		if err != nil || !replayed || replayedPlan.ID != plan.ID {
			t.Fatalf("runtime native plan replay = %+v replayed=%t err=%v", replayedPlan, replayed, err)
		}
	})
}

func TestDatabaseRoleBoundaryRunsERC20SweepPlanningAsTheRuntimeRole(t *testing.T) {
	t.Parallel()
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

	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := evmsweep.NewStore(runtime, sweepPolicySet(t, asset))
		if err != nil {
			t.Fatal(err)
		}
		session, err := store.QueueSession(t.Context(), evmsweep.QueueSessionRequest{
			BlockchainID: asset.BlockchainID,
			ChainAssetID: asset.TokenAssetID, RequestToken: uuid.New(),
			CreatedBy: "database-role-erc20-boundary-test",
		})
		if err != nil {
			t.Fatalf("runtime queue ERC-20 session: %v", err)
		}
		lease, err := store.ClaimPlanningForNetworks(
			t.Context(), "database-role-erc20-runtime", time.Minute,
			[]uuid.UUID{asset.BlockchainID},
		)
		if err != nil {
			t.Fatalf("runtime claim ERC-20 session: %v", err)
		}
		page, err := store.AdvancePlanningPage(t.Context(), *lease, 10)
		if err != nil || !page.Completed || page.Enrolled != 1 || page.Skipped != 0 {
			t.Fatalf("runtime page ERC-20 session = %+v err=%v", page, err)
		}
		var item models.EVMSweepItem
		if err := runtime.Where("session_id = ?", session.ID).Take(&item).Error; err != nil {
			t.Fatalf("runtime load ERC-20 item: %v", err)
		}
		fixture.db, fixture.store, fixture.item = runtime, store, item
		balanceNode := &fakeERC20BalanceNode{
			chainID: big.NewInt(8453), tokenBalance: big.NewInt(1_200_000_000),
			nativeBalance: big.NewInt(180_000),
		}
		observation, replayed, err := store.ObserveERC20Balances(
			t.Context(), item.ID,
			erc20ObservationNetwork(t, fixture, "role-boundary-erc20-balance", balanceNode),
		)
		if err != nil || replayed {
			t.Fatalf("runtime ERC-20 observation = %+v replayed=%t err=%v",
				observation, replayed, err)
		}
		replayedObservation, replayed, err := store.ObserveERC20Balances(
			t.Context(), item.ID,
			erc20ObservationNetwork(t, fixture, "role-boundary-erc20-replay", balanceNode),
		)
		if err != nil || !replayed || replayedObservation.ID != observation.ID {
			t.Fatalf("runtime ERC-20 observation replay = %+v replayed=%t err=%v",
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
			t.Fatalf("runtime ERC-20 plan = %+v legs=%d replayed=%t err=%v",
				plan, len(legs), replayed, err)
		}
		replayedPlan, replayedLegs, replayed, err := store.PlanERC20Legs(
			t.Context(), item.ID, observation.ID,
			erc20PlanningNetwork(t, fixture, "role-boundary-erc20-fee-replay",
				&fakeERC20PlanningNode{chainID: big.NewInt(8453)}, policy),
		)
		if err != nil || !replayed || replayedPlan.ID != plan.ID ||
			len(replayedLegs) != 1 || replayedLegs[0].ID != legs[0].ID {
			t.Fatalf("runtime ERC-20 plan replay = %+v legs=%d replayed=%t err=%v",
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
