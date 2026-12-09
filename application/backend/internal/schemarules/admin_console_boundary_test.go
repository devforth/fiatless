package schemarules

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Checks SQLSTATE and message: a bare error also passes on a typo'd column or a missing row.
func requireConsoleRefusal(t *testing.T, err error, wantState, wantMessage, operation string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s unexpectedly succeeded", operation)
	}
	if got := testutil.PostgresCode(err); got != wantState {
		t.Fatalf("%s SQLSTATE = %q, want %q: %v", operation, got, wantState, err)
	}
	if !strings.Contains(err.Error(), wantMessage) {
		t.Fatalf("%s refused for the wrong reason: %v (want %q)", operation, err, wantMessage)
	}
}

func consoleAuditInsert(admin *gorm.DB, id uuid.UUID, actorType, action string) error {
	return admin.Session(&gorm.Session{NewDB: true}).Exec(`
		INSERT INTO audit_events (
			id, actor_type, actor_id, action, target_type, target_id, metadata
		) VALUES (?, ?, 'ops@example.com', ?, 'admin_user', 'console-boundary', '{}'::jsonb)
	`, id, actorType, action).Error
}

func TestAdminConsoleRecordsWhoMadeAChange(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	id := uuid.New()

	testutil.WithPostgresRole(t, db, testutil.PostgresAdminRole, func(admin *gorm.DB) {
		if err := consoleAuditInsert(admin, id, "admin_user", "admin_console.admin_users.create"); err != nil {
			t.Fatalf("console audit insert: %v", err)
		}
	})

	var stored struct {
		ActorType  string    `gorm:"column:actor_type"`
		ActorID    string    `gorm:"column:actor_id"`
		Action     string    `gorm:"column:action"`
		OccurredAt time.Time `gorm:"column:occurred_at"`
		Drift      float64   `gorm:"column:drift_seconds"`
	}
	if err := db.Raw(`
		SELECT actor_type, actor_id, action, occurred_at,
		       abs(extract(epoch FROM (clock_timestamp() - occurred_at))) AS drift_seconds
		  FROM audit_events WHERE id = ?
	`, id).Scan(&stored).Error; err != nil {
		t.Fatalf("read console audit row: %v", err)
	}
	if stored.ActorType != "admin_user" || stored.ActorID != "ops@example.com" {
		t.Fatalf("stored actor = %s/%s", stored.ActorType, stored.ActorID)
	}
	if stored.Action != "admin_console.admin_users.create" {
		t.Fatalf("stored action = %q", stored.Action)
	}
	if stored.OccurredAt.IsZero() || stored.Drift > 60 {
		t.Fatalf("occurred_at = %s (%.0fs from the database clock)", stored.OccurredAt, stored.Drift)
	}
}

func TestAdminConsoleCannotStampItsOwnTime(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	id := uuid.New()

	testutil.WithPostgresRole(t, db, testutil.PostgresAdminRole, func(admin *gorm.DB) {
		if err := admin.Session(&gorm.Session{NewDB: true}).Exec(`
			INSERT INTO audit_events (
				id, actor_type, actor_id, action, target_type, target_id, metadata,
				occurred_at, created_at
			) VALUES (?, 'admin_user', 'ops@example.com', 'admin_console.admin_users.delete',
			          'admin_user', 'console-boundary', '{}'::jsonb,
			          TIMESTAMPTZ '2001-01-01 00:00:00Z', TIMESTAMPTZ '2001-01-01 00:00:00Z')
		`, id).Error; err != nil {
			t.Fatalf("console audit insert: %v", err)
		}
	})

	var backdated bool
	if err := db.Raw(`
		SELECT occurred_at < clock_timestamp() - INTERVAL '1 hour'
		     OR created_at < clock_timestamp() - INTERVAL '1 hour'
		  FROM audit_events WHERE id = ?
	`, id).Scan(&backdated).Error; err != nil {
		t.Fatalf("read console audit row: %v", err)
	}
	if backdated {
		t.Fatal("the console backdated its own audit evidence")
	}
}

func TestAdminConsoleCannotForgeEvidenceOutsideItsNamespace(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)

	testutil.WithPostgresRole(t, db, testutil.PostgresAdminRole, func(admin *gorm.DB) {
		for _, forgery := range []struct {
			name       string
			actorType  string
			action     string
			wantReason string
		}{
			{"a worker's evidence", "worker", "admin_console.admin_users.create",
				"the console may only record admin_user actions"},
			{"a system action", "system", "admin_console.admin_users.create",
				"the console may only record admin_user actions"},
			{"another action's audit", "admin_user", "chain_sync_checkpoint.clear_halt",
				"the console may only record admin_console.* actions"},
			{"an asset activation", "admin_user", "chain_asset.enable",
				"the console may only record admin_console.* actions"},
			{"a bare namespace", "admin_user", "admin_console",
				"the console may only record admin_console.* actions"},
			{"a namespace lookalike", "admin_user", "admin_console_forged.thing",
				"the console may only record admin_console.* actions"},
		} {
			requireConsoleRefusal(t,
				consoleAuditInsert(admin, uuid.New(), forgery.actorType, forgery.action),
				"42501", forgery.wantReason, "console forging "+forgery.name)
		}

		requireConsoleRefusal(t,
			admin.Session(&gorm.Session{NewDB: true}).
				Exec("UPDATE audit_events SET actor_id = 'somebody-else' WHERE false").Error,
			"42501", "permission denied", "console updating audit_events")
		requireConsoleRefusal(t,
			admin.Session(&gorm.Session{NewDB: true}).
				Exec("DELETE FROM audit_events WHERE false").Error,
			"42501", "permission denied", "console deleting audit_events")
	})

	// Control: the runtime role still writes audit events, so the refusals above are the guard's.
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := runtime.Session(&gorm.Session{NewDB: true}).Exec(`
			INSERT INTO audit_events (
				id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at
			) VALUES (?, 'admin_user', 'alice@example.com', 'chain_sync_checkpoint.clear_halt',
			          'chain_sync_checkpoint', 'console-boundary', '{}'::jsonb, clock_timestamp())
		`, uuid.New()).Error; err != nil {
			t.Fatalf("runtime audit insert: %v", err)
		}
	})
}

func TestAdminConsoleCannotResolveAReconciliationCase(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)

	testutil.WithPostgresRole(t, db, testutil.PostgresAdminRole, func(admin *gorm.DB) {
		if err := admin.Session(&gorm.Session{NewDB: true}).
			Exec("SELECT id FROM outbound_reconciliation_cases WHERE false").Error; err != nil {
			t.Fatalf("console read of reconciliation cases: %v", err)
		}
		for _, statement := range []string{
			"UPDATE outbound_reconciliation_cases SET status = 'resolved' WHERE false",
			"UPDATE outbound_reconciliation_cases SET resolution_code = 'x' WHERE false",
			"INSERT INTO outbound_reconciliation_cases (id) VALUES (gen_random_uuid())",
			"DELETE FROM outbound_reconciliation_cases WHERE false",
			"UPDATE withdrawals SET status = 'failed' WHERE false",
			"UPDATE chain_sync_checkpoints SET halted_at = NULL WHERE false",
		} {
			requireConsoleRefusal(t,
				admin.Session(&gorm.Session{NewDB: true}).Exec(statement).Error,
				"42501", "permission denied", "console: "+statement)
		}
	})

	// Control: the runtime role, which ResolveCase runs as, does hold the privilege.
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := runtime.Session(&gorm.Session{NewDB: true}).
			Exec("UPDATE outbound_reconciliation_cases SET status = status WHERE false").Error; err != nil {
			t.Fatalf("runtime update of reconciliation cases: %v", err)
		}
	})
}

// Migrations seed only security_admin; observer and operator are created by the console at boot.
func TestAdminUserRolesReferenceARow(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)

	insert := func(role string) error {
		id := uuid.New()
		return db.Exec(`
			INSERT INTO admin_users (id, email, password_hash, role)
			VALUES (?, ?, 'role-set-hash', ?)
		`, id, "role-set-"+id.String()+"@example.test", role).Error
	}

	if err := insert("security_admin"); err != nil {
		t.Fatalf("security_admin was refused: %v", err)
	}

	for _, role := range []string{"observer", "operator"} {
		requireConsoleRefusal(t, insert(role),
			"23503", "fk_admin_users_role", "console-seeded role "+role+" before boot")
	}

	if err := db.Exec(`
		INSERT INTO admin_roles (name, label, permissions)
		VALUES ('finance', 'Finance', '["withdrawals:list"]'::jsonb)
	`).Error; err != nil {
		t.Fatalf("a custom role was refused: %v", err)
	}
	if err := insert("finance"); err != nil {
		t.Fatalf("an account could not hold a custom role: %v", err)
	}

	for _, role := range []string{
		"superadmin",
		"user",
		"SECURITY_ADMIN",
		"security-admin",
		"opreator",
		"",
		"root",
	} {
		requireConsoleRefusal(t, insert(role),
			"23503", "fk_admin_users_role", "admin_users role "+role)
	}

	id := uuid.New()
	if err := db.Exec(`
		INSERT INTO admin_users (id, email, password_hash, role)
		VALUES (?, ?, 'role-set-hash', 'security_admin')
	`, id, "role-set-"+id.String()+"@example.test").Error; err != nil {
		t.Fatal(err)
	}
	requireConsoleRefusal(t,
		db.Exec("UPDATE admin_users SET role = 'superadmin' WHERE id = ?", id).Error,
		"23503", "fk_admin_users_role", "escalate a stored role")

	// 23001, not 23503: only RESTRICT reports restrict_violation, so this also pins RESTRICT over NO ACTION.
	requireConsoleRefusal(t,
		db.Exec("DELETE FROM admin_roles WHERE name = 'finance'").Error,
		"23001", "fk_admin_users_role", "delete a role that accounts hold")

	for _, name := range []string{"Finance", "fin ance", "finance!", "1finance", "f"} {
		requireConsoleRefusal(t, db.Exec(`
			INSERT INTO admin_roles (name, label) VALUES (?, 'x')
		`, name).Error, "23514", "ck_admin_roles_name", "role name "+name)
	}

	// [["ok"]] needs strict jsonpath: lax mode unwraps the nested array and sees a string.
	for _, permissions := range []string{
		`{}`, `["ok", 7]`, `["ok", ""]`, `"ok"`, `7`,
		`[["ok"]]`, `[["ok"], "fine"]`, `[null]`, `[true]`,
	} {
		requireConsoleRefusal(t, db.Exec(`
			INSERT INTO admin_roles (name, label, permissions) VALUES ('shapecheck', 'x', ?::jsonb)
		`, permissions).Error, "23514", "ck_admin_roles_permissions", "permissions "+permissions)
	}

	var constraints int64
	if err := db.Raw(`
		SELECT count(*) FROM pg_constraint
		 WHERE conname = 'fk_admin_users_role'
		   AND conrelid = 'public.admin_users'::regclass
		   AND confrelid = 'public.admin_roles'::regclass
		   AND contype = 'f'
	`).Scan(&constraints).Error; err != nil {
		t.Fatal(err)
	}
	if constraints != 1 {
		t.Fatalf("admin_users.role does not reference admin_roles (%d matching constraints)", constraints)
	}
	var orphans int64
	if err := db.Raw(`
		SELECT count(*) FROM admin_users u
		 LEFT JOIN admin_roles r ON r.name = u.role
		 WHERE r.name IS NULL
	`).Scan(&orphans).Error; err != nil {
		t.Fatal(err)
	}
	if orphans != 0 {
		t.Fatalf("%d admin_users rows name a role with no row", orphans)
	}
}

// AdminForth's bulk delete runs beforeSave hooks concurrently, so only a serialized trigger can hold this.
func TestConsoleRoleAdministrationSurvivesConcurrentDeletes(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)

	// The plain account matters: deleting every account empties the console, which the exemption allows.
	for _, role := range []struct{ name, permissions string }{
		// Both keys, matching ROLE_ADMINISTRATION_KEYS in lockout.ts.
		{"grantor", `["admin_roles:edit", "admin_roles:show"]`},
		{"plain", `["wallets:list"]`},
	} {
		if err := db.Exec(`
			INSERT INTO admin_roles (name, label, permissions) VALUES (?, ?, ?::jsonb)
		`, role.name, role.name, role.permissions).Error; err != nil {
			t.Fatal(err)
		}
	}
	boss, deputy, bystander := uuid.New(), uuid.New(), uuid.New()
	for _, account := range []struct {
		id   uuid.UUID
		role string
	}{{boss, "security_admin"}, {deputy, "grantor"}, {bystander, "plain"}} {
		if err := db.Exec(`
			INSERT INTO admin_users (id, email, password_hash, role)
			VALUES (?, ?, 'administration-hash', ?)
		`, account.id, "admin-"+account.id.String()+"@example.test", account.role).Error; err != nil {
			t.Fatal(err)
		}
	}

	requireConsoleRefusal(t, db.Exec(
		"DELETE FROM admin_users WHERE id IN (?, ?)", boss, deputy).Error,
		"23514", "refusing to leave no account holding",
		"deleting every administrator in one statement")

	first := db.Session(&gorm.Session{NewDB: true}).Begin()
	if err := first.Exec("DELETE FROM admin_users WHERE id = ?", boss).Error; err != nil {
		t.Fatalf("first delete: %v", err)
	}

	type outcome struct{ err error }
	second := make(chan outcome, 1)
	go func() {
		tx := db.Session(&gorm.Session{NewDB: true}).Begin()
		err := tx.Exec("DELETE FROM admin_users WHERE id = ?", deputy).Error
		if err == nil {
			err = tx.Commit().Error
		} else {
			tx.Rollback()
		}
		second <- outcome{err}
	}()

	// Must be blocked on the lock: otherwise a lost race would pass without the trigger.
	waitForLockWaiter(t, db)

	if err := first.Commit().Error; err != nil {
		t.Fatalf("first commit: %v", err)
	}

	got := <-second
	requireConsoleRefusal(t, got.err,
		"23514", "refusing to leave no account holding",
		"deleting the last administrator concurrently")

	var administrators int64
	if err := db.Raw(`
		SELECT count(*) FROM admin_users u JOIN admin_roles r ON r.name = u.role
		 WHERE r.permissions @> '["admin_roles:edit", "admin_roles:show"]'::jsonb
		    OR r.permissions @> '["*"]'::jsonb
	`).Scan(&administrators).Error; err != nil {
		t.Fatal(err)
	}
	if administrators != 1 {
		t.Fatalf("administrators after the pair = %d, want 1", administrators)
	}

	requireConsoleRefusal(t, db.Exec(
		"UPDATE admin_roles SET permissions = '[]'::jsonb WHERE name = 'grantor'").Error,
		"23514", "refusing to leave no account holding",
		"emptying the last administering role")

	if err := db.Exec("DELETE FROM admin_users WHERE id = ?", deputy).Error; err == nil {
		t.Fatal("deleting the last administrator while it is the last account was allowed by the count, not the exemption")
	}
	if err := db.Exec("DELETE FROM admin_users").Error; err != nil {
		t.Fatalf("emptying admin_users entirely: %v", err)
	}
	if err := db.Exec(
		"UPDATE admin_roles SET permissions = '[]'::jsonb WHERE name = 'grantor'").Error; err != nil {
		t.Fatalf("editing a role with no accounts at all: %v", err)
	}
}

func waitForLockWaiter(t *testing.T, db *gorm.DB) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int64
		if err := db.Raw(`
			SELECT count(*) FROM pg_stat_activity
			 WHERE wait_event_type = 'Lock' AND state = 'active' AND datname = current_database()
		`).Scan(&waiting).Error; err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("no backend ever waited on a lock: the second transaction did not contend")
}

// Lives in Go: the admin image has no database to read the guard from, so a TypeScript test would fail the build.
func TestConsoleRoleAdministrationMatchesTheConsolesOwnKeys(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	var guard string
	if err := db.Raw(`SELECT prosrc FROM pg_proc
		WHERE oid = to_regprocedure('public.assert_console_role_administration()')`).Scan(&guard).Error; err != nil {
		t.Fatalf("read the role administration guard: %v", err)
	}
	declared := regexp.MustCompile(
		`administration_keys CONSTANT JSONB := '(\[[^']*\])'::jsonb`).FindStringSubmatch(guard)
	if declared == nil {
		t.Fatal("the role administration guard no longer declares administration_keys")
	}
	var fromSQL []string
	if err := json.Unmarshal([]byte(declared[1]), &fromSQL); err != nil {
		t.Fatalf("administration_keys is not a JSON array: %v", err)
	}

	lockout, err := os.ReadFile(filepath.Join("..", "..", "..",
		"frontend", "admin-app", "src", "lockout.ts"))
	if err != nil {
		t.Fatalf("read lockout.ts: %v", err)
	}
	block := regexp.MustCompile(
		`(?s)ROLE_ADMINISTRATION_KEYS = \[(.*?)\] as const`).FindSubmatch(lockout)
	if block == nil {
		t.Fatal("lockout.ts no longer declares ROLE_ADMINISTRATION_KEYS as a literal list")
	}
	var fromTS []string
	for _, call := range regexp.MustCompile(
		`resourceKey\("([^"]+)",\s*"([^"]+)"\)`).FindAllSubmatch(block[1], -1) {
		fromTS = append(fromTS, string(call[1])+":"+string(call[2]))
	}

	sort.Strings(fromSQL)
	sort.Strings(fromTS)
	if len(fromTS) == 0 {
		t.Fatal("no resourceKey() calls found in ROLE_ADMINISTRATION_KEYS")
	}
	if !databaseRoleEqualStrings(fromSQL, fromTS) {
		t.Fatalf("the role administration guard counts %v, lockout.ts counts %v", fromSQL, fromTS)
	}
}
