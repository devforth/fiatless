package schemarules

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"gorm.io/gorm"
)

// Bitcoin's consolidation tables: the other families' sweeps are withdrawals.
var databaseRoleSweepTables = []string{
	"bitcoin_sweep_runs",
	"bitcoin_sweep_intents",
	"bitcoin_sweep_broadcast_attempts",
	"bitcoin_sweep_transaction_links",
}

var databaseRoleAdminBaselineReads = []string{
	"admin_users",
	"blockchains",
	"chain_transactions",
	"chains",
	"coins",
	"confirmation_policy_heads",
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
	// Each wallet's last activity, which the Wallets list sorts by: a date, no amount.
	"wallet_activity",
	// The assets each wallet moved or a credited gap counts for it, which the Wallets list searches: no amount.
	"wallet_assets",
	// The payments resource; a view, so the console still cannot read chain_effects.
	"customer_payments",
	"market_rate_observations",
	"market_rate_provider_polls",
	// Each coin's daily close, by which the treasury charts value a past day.
	"market_rate_daily",
	// Each payment's and payout's USD rate as it confirmed, which the lists and the money charts show.
	"transaction_usd_rates",
	// The payout approval's mode and limits: Home's quiet line reads whether they are the shipped ones.
	"payout_approval_settings",
	// The console lists open treasury incidents and acknowledges them.
	"treasury_incidents",
	// Whether treasury funding is counted per network and asset, since when, or why not.
	"treasury_funding_gates",
	"treasury_funding_status",
	// The treasury's XRPL reading, whose reserve the console takes off what can be paid out.
	"xrpl_account_reserves",
	// The treasury's custody reading and the counts made of its gap, which Home listens to.
	"treasury_counts",
	"treasury_custody",
	// Console sign-in sessions, which the console also writes and revokes.
	"admin_console_sessions",
	// The console assistant's conversations, written by the console only.
	"agent_sessions",
	"agent_turns",
	// The operators' own AI clients' connections, written by the console only.
	"mcp_connections",
	// The deposit gaps resource; a view, so the console reads no reading or credit evidence directly.
	"deposit_gaps",
	// Lane items set aside for an operator; no AdminForth resource, Home lists them through a gated route.
	"lane_item_quarantine",
	// A held Tron token's one hold row (ids and a time), so the Payouts page says why its payouts wait.
	"outbound_fee_limit_holds",
	// What a Tron or EVM lane last read its treasury can fund, per asset: the Payouts page and Home say who waits.
	"treasury_payout_headroom",
	// Each network's auto sweep switch, which the network pages show.
	"chain_sweep_switches",
	// The Cases page: undecided arrivals per payment, counted for its badge.
	"unrequested_arrivals",
	"unrequested_arrival_incidents",
	"unrequested_arrival_payments",
	// An asset's coin symbol, a view, so no read needs chain_assets; what an address asked for.
	"chain_asset_symbols",
	"deposit_wallet_requested_assets",
	// What moved the money where the ledger counts more at a customer address; a view, no address.
	"deposit_gap_outflows",
	// The Assets page: each asset's network, contract and capabilities; a view, so no read needs
	// chain_assets. The Prices page: each price source's state.
	"chain_asset_deployments",
	"market_rate_source_states",
	// The catalog reads each network's active confirmation rule beside its head, never the merchant API.
	"confirmation_policies",
	// A network's page reads its newest fee limits; the change goes through the api's door.
	"evm_fee_policies",
	// What a customer address accepts, the all-assets mode included; a view, read by the customer pages.
	"deposit_wallet_accepted_assets",
	// A network its node's plan reads cheaply, which Home and its page warn of.
	"node_read_modes",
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

// The runtime keeps a pending payment's verdicts and its triggers drop them, with the grants it holds; the console reads
// the payment through customer_payments and never the kept list, which no one updates.
func TestDatabaseRoleBoundaryKeepsPendingVerdictsToTheRuntime(t *testing.T) {
	t.Parallel()
	n := seedVerdictNetwork(t, nil, "tron")
	h := n.hookPayments(t)
	ids := "{" + h.p.String() + "," + h.q.String() + "," + h.h.String() + "}"
	testutil.WithPostgresRole(t, n.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		as := runtime.Session(&gorm.Session{NewDB: true})
		if err := as.Exec(sqlfrag.KeepPendingOwnSpends, ids).Error; err != nil {
			t.Fatalf("the runtime keeping verdicts: %v", err)
		}
		for _, statement := range []string{
			`UPDATE chain_events SET status = 'orphaned' WHERE id = '` + h.e1.String() + `'`,
			`INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
			 SELECT gen_random_uuid(), '` + n.stranger2 + `', meta_id, 80, 'm/44h/0h/0h/0/80' FROM wallets
			  WHERE id = '` + n.walletID.String() + `'`,
		} {
			if err := as.Exec(statement).Error; err != nil {
				t.Fatalf("the runtime: %s: %v", statement, err)
			}
		}
		databaseRoleRequireSQLState(t, as.Exec(`UPDATE pending_own_spend_verdicts SET verdicts = '{}'`).Error, "42501",
			"the runtime editing a kept verdict")
	})
	// Only a network's start-over deletes a wallet, as the schema owner.
	testutil.MustExec(t, n.db, `DELETE FROM wallets WHERE id = ?`, n.hotWalletID)
	for name, payment := range map[string]uuid.UUID{"P": h.p, "Q": h.q, "H": h.h} {
		if keptVerdicts(t, n.db, payment) != "" {
			t.Errorf("the changes left %s's verdicts kept", name)
		}
	}
	testutil.WithPostgresRole(t, n.db, testutil.PostgresAdminRole, func(admin *gorm.DB) {
		as := admin.Session(&gorm.Session{NewDB: true})
		var listed int64
		if err := as.Raw(`SELECT count(*) FROM customer_payments WHERE blockchain_id = ?`, n.blockchainID).
			Row().Scan(&listed); err != nil || listed == 0 {
			t.Fatalf("the console listed %d payments (%v), want some", listed, err)
		}
		databaseRoleRequireSQLState(t, as.Exec(`SELECT count(*) FROM pending_own_spend_verdicts`).Error, "42501",
			"the console reading the kept verdicts")
	})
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
	// treasury_incidents: the three acknowledgement columns only; a trigger allows one acknowledgement.
	// admin_console_sessions: console sign-in sessions.
	// agent_sessions, agent_turns: the assistant's conversations.
	// mcp_connections: the operators' own AI clients' connections.
	// lane_item_quarantine: DELETE only, the Retry door that returns a set-aside item to its lane.
	// node_read_modes: the two check_requested columns only: Check again asks the api to check a plan.
	if got := databaseRoleMutableRelations(t, db, testutil.PostgresAdminRole); !databaseRoleEqualStrings(got, []string{"admin_console_sessions", "admin_roles", "admin_users", "agent_sessions", "agent_turns", "audit_events", "lane_item_quarantine", "mcp_connections", "node_read_modes", "treasury_incidents"}) {
		t.Fatalf("AdminForth mutable relations = %v, want [admin_console_sessions admin_roles admin_users agent_sessions agent_turns audit_events lane_item_quarantine mcp_connections node_read_modes treasury_incidents]", got)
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

// The runtime wrote a row shaped as a person's console decision and held UPDATE and DELETE on the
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
			Exec("SELECT count(*) FROM history_backfill_jobs").Error,
			"42501", "permission denied for table history_backfill_jobs", "the console reading the history cursors")
	})
}

// The console's enrolment statement, as twoFactor.ts holds it, run as the console's login. It
// fills only an empty slot, under the password the sign-in started with, spending its code, beside its own audit row.
func TestDatabaseRoleBoundaryLetsTheConsoleEnrolOnlyIntoAnEmptySlot(t *testing.T) {
	t.Parallel()
	source, err := os.ReadFile(filepath.Join("..", "..", "..", "frontend", "admin-app", "src", "twoFactor.ts"))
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
		rows, err := console.Query(ctx, string(statement[1]), id.String(), secret, step, hash, uuid.NewString(),
			"enrol-request", "203.0.113.7", "probe-agent")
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
			    AND metadata = jsonb_build_object('actor_role', 'security_admin', 'actor_account_id', ?::text)
			    AND occurred_at IS NOT NULL
			    AND request_id = 'enrol-request' AND source_ip = '203.0.113.7' AND user_agent = 'probe-agent')
			FROM admin_users WHERE id = ?`, id, id, id, id).Scan(&got).Error; err != nil {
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

// The console's first-password statement, as firstPassword.ts holds it, run as the console's login. It replaces
// only a first password, under the hash the sign-in checked, once, beside its own audit row naming the request.
func TestDatabaseRoleBoundaryLetsTheConsoleReplaceOnlyAFirstPassword(t *testing.T) {
	t.Parallel()
	source, err := os.ReadFile(filepath.Join("..", "..", "..", "frontend", "admin-app", "src", "firstPassword.ts"))
	if err != nil {
		t.Fatal(err)
	}
	statement := regexp.MustCompile("(?s)\nexport const FIRST_PASSWORD_SQL = `([^`]*)`;").FindSubmatch(source)
	if statement == nil {
		t.Fatal("firstPassword.ts no longer holds FIRST_PASSWORD_SQL as a literal")
	}
	db := testutil.NewPostgresDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	console, err := pgx.Connect(ctx, testutil.PostgresRoleDSN(t, db, testutil.PostgresAdminRole))
	if err != nil {
		t.Fatal(err)
	}
	defer console.Close(context.Background())

	account := func(required bool) uuid.UUID {
		id := uuid.New()
		testutil.MustExec(t, db, `INSERT INTO admin_users (id, email, password_hash, role, password_change_required)
			VALUES (?, ?, 'first-hash', 'security_admin', ?)`, id, id.String()+"@example.com", required)
		return id
	}
	replace := func(id uuid.UUID, checked string) int {
		rows, err := console.Query(ctx, string(statement[1]), id.String(), "own-hash", checked, uuid.NewString(),
			"first-request", "198.51.100.4", "probe-agent")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		replaced := 0
		for rows.Next() {
			replaced++
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("replace %s: %v", id, err)
		}
		return replaced
	}
	state := func(id uuid.UUID) string {
		var got string
		if err := db.Raw(`SELECT password_hash || '/' || password_change_required::text || '/' ||
			(SELECT count(*) FROM audit_events WHERE target_id = ?::text
			    AND action = 'admin_console.admin_users.first_password_set' AND actor_type = 'admin_user'
			    AND actor_id = ?::text || '@example.com'
			    AND metadata = jsonb_build_object('actor_role', 'security_admin', 'actor_account_id', ?::text)
			    AND request_id = 'first-request' AND source_ip = '198.51.100.4' AND user_agent = 'probe-agent')
			FROM admin_users WHERE id = ?`, id, id, id, id).Scan(&got).Error; err != nil {
			t.Fatal(err)
		}
		return got
	}

	first := account(true)
	if got := replace(first, "first-hash"); got != 1 || state(first) != "own-hash/false/1" {
		t.Fatalf("a first password: %d rows, state %s, want 1 and own-hash/false/1", got, state(first))
	}
	if got := replace(first, "own-hash"); got != 0 || state(first) != "own-hash/false/1" {
		t.Fatalf("a replaced first password was replaced again: %d rows, state %s", got, state(first))
	}
	changed := account(true)
	if got := replace(changed, "another-hash"); got != 0 || state(changed) != "first-hash/true/0" {
		t.Fatalf("a sign-in checked under another password replaced it: %d rows, state %s", got, state(changed))
	}
	own := account(false)
	if got := replace(own, "first-hash"); got != 0 || state(own) != "first-hash/false/0" {
		t.Fatalf("an account's own password was replaced through the first-password step: %d rows, state %s", got, state(own))
	}
	// A printed one inside its day is replaced and its deadline goes with it; past it, nothing moves.
	printed := func(expires string) uuid.UUID {
		id := account(true)
		testutil.MustExec(t, db, `UPDATE admin_users SET first_password_expires_at = now() + ?::interval WHERE id = ?`,
			expires, id)
		return id
	}
	deadline := func(id uuid.UUID) string {
		var got string
		if err := db.Raw(`SELECT coalesce(first_password_expires_at::text, 'none') FROM admin_users WHERE id = ?`, id).
			Scan(&got).Error; err != nil {
			t.Fatal(err)
		}
		return got
	}
	inside := printed("1 hour")
	if got := replace(inside, "first-hash"); got != 1 || state(inside) != "own-hash/false/1" || deadline(inside) != "none" {
		t.Fatalf("a printed password inside its day: %d rows, state %s, deadline %s", got, state(inside), deadline(inside))
	}
	expired := printed("-1 second")
	if got := replace(expired, "first-hash"); got != 0 || state(expired) != "first-hash/true/0" || deadline(expired) == "none" {
		t.Fatalf("an expired printed password was replaced: %d rows, state %s", got, state(expired))
	}
}

// The console's start drop (bootstrapAdmin.ts DROP_EXPIRED_FIRST_SQL), as its own login: it removes the
// only account while that account's printed password expired unused, and nothing else, so the start makes it again;
// the drop writes its own audit row in the same statement, and a row the trail refuses keeps the account.
func TestDatabaseRoleBoundaryDropsOnlyAnExpiredPrintedFirstAccount(t *testing.T) {
	t.Parallel()
	source, err := os.ReadFile(filepath.Join("..", "..", "..", "frontend", "admin-app", "src", "bootstrapAdmin.ts"))
	if err != nil {
		t.Fatal(err)
	}
	statement := regexp.MustCompile("(?s)\nexport const DROP_EXPIRED_FIRST_SQL = `([^`]*)`;").FindSubmatch(source)
	if statement == nil {
		t.Fatal("bootstrapAdmin.ts no longer holds DROP_EXPIRED_FIRST_SQL as a literal")
	}
	db := testutil.NewPostgresDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	console, err := pgx.Connect(ctx, testutil.PostgresRoleDSN(t, db, testutil.PostgresAdminRole))
	if err != nil {
		t.Fatal(err)
	}
	defer console.Close(context.Background())

	for _, test := range []struct {
		name     string
		accounts []string // password_change_required/deadline of each account, the first one asked about
		refused  bool     // the console may not write audit rows
		dropped  bool
	}{
		{"the only account, its printed password expired", []string{"true/-1 second"}, false, true},
		{"the only account, its printed password inside its day", []string{"true/1 hour"}, false, false},
		{"the only account, a password nobody printed", []string{"true/"}, false, false},
		{"the only account, its own password", []string{"false/-1 second"}, false, false},
		{"beside another account", []string{"true/-1 second", "false/"}, false, false},
		{"its audit row refused", []string{"true/-1 second"}, true, false},
	} {
		testutil.MustExec(t, db, `DELETE FROM admin_users`)
		if test.refused {
			testutil.MustExec(t, db, `REVOKE INSERT ON audit_events FROM `+testutil.PostgresAdminRole)
		}
		var first string
		for i, spec := range test.accounts {
			required, deadline, _ := strings.Cut(spec, "/")
			id := uuid.NewString()
			if i == 0 {
				first = id
			}
			testutil.MustExec(t, db, `INSERT INTO admin_users (id, email, password_hash, role, password_change_required,
				first_password_expires_at) VALUES (?, ? || '@example.com', 'hash', 'security_admin', ?,
				now() + nullif(?, '')::interval)`, id, id, required == "true", deadline)
		}
		removed := 0
		rows, err := console.Query(ctx, string(statement[1]))
		if err == nil {
			for rows.Next() {
				removed++
			}
			rows.Close()
			err = rows.Err()
		}
		if test.refused {
			testutil.MustExec(t, db, `GRANT INSERT ON audit_events TO `+testutil.PostgresAdminRole)
		}
		if (err != nil) != test.refused {
			t.Fatalf("%s: %v", test.name, err)
		}
		var left int
		if err := db.Raw(`SELECT count(*) FROM admin_users`).Scan(&left).Error; err != nil {
			t.Fatal(err)
		}
		if want := map[bool]int{true: 1, false: 0}[test.dropped]; removed != want || left != len(test.accounts)-want {
			t.Fatalf("%s: removed %d, %d left, want %d removed", test.name, removed, left, want)
		}
		var recorded int
		if err := db.Raw(`SELECT count(*) FROM audit_events WHERE target_id = ? AND actor_type = 'admin_user'
			AND actor_id = 'console-startup' AND action = 'admin_console.admin_users.delete' AND target_type = 'admin_user'
			AND before_state = jsonb_build_object('email', ? || '@example.com', 'role', 'security_admin')
			AND metadata = '{"actor_role": null, "first_password_expired": true}'`, first, first).
			Scan(&recorded).Error; err != nil {
			t.Fatal(err)
		}
		if want := map[bool]int{true: 1, false: 0}[test.dropped]; recorded != want {
			t.Fatalf("%s: %d audit rows of the drop, want %d", test.name, recorded, want)
		}
	}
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
	if got := testutil.PostgresCode(err); got != want {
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
