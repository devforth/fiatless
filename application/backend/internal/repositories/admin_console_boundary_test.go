package repositories_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// requireConsoleRefusal asserts both halves of a refusal: the SQLSTATE and the
// reason. A test that accepts "some error happened" passes when the statement
// was rejected for an unrelated reason — a misspelled column, a missing row —
// and then keeps passing after the guard it was written for is removed.
func requireConsoleRefusal(t *testing.T, err error, wantState, wantMessage, operation string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s unexpectedly succeeded", operation)
	}
	if got := postgresCode(err); got != wantState {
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

// TestAdminConsoleRecordsWhoMadeAChange.
//
// The console's mutations used to be anonymous: chain configuration went to the
// backend under a static service key, and admin_users writes went straight to
// the table. Migration 107 gives the console exactly enough privilege to name
// the human — INSERT on an append-only table, inside one action namespace — and
// this is the positive half of that: the row it is supposed to be able to write.
func TestAdminConsoleRecordsWhoMadeAChange(t *testing.T) {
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
	// The console never sent occurred_at; the database stamped it.
	if stored.OccurredAt.IsZero() || stored.Drift > 60 {
		t.Fatalf("occurred_at = %s (%.0fs from the database clock)", stored.OccurredAt, stored.Drift)
	}
}

// TestAdminConsoleCannotStampItsOwnTime.
//
// A console container with a skewed clock must not be able to interleave an
// incident's evidence wrongly, and an operator must not be able to backdate
// their own action.
func TestAdminConsoleCannotStampItsOwnTime(t *testing.T) {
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

// TestAdminConsoleCannotForgeEvidenceOutsideItsNamespace.
//
// INSERT on audit_events is the one write migration 107 adds. Without a
// namespace guard it would also be the ability to fabricate a worker's evidence
// or another action's — most dangerously a `chain_sync_checkpoint.clear_halt`
// row, which is what `fiatless clear-halt` writes when a human returns a halted
// chain to service.
func TestAdminConsoleCannotForgeEvidenceOutsideItsNamespace(t *testing.T) {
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

		// And an already-written row cannot be edited or erased.
		requireConsoleRefusal(t,
			admin.Session(&gorm.Session{NewDB: true}).
				Exec("UPDATE audit_events SET actor_id = 'somebody-else' WHERE false").Error,
			"42501", "permission denied", "console updating audit_events")
		requireConsoleRefusal(t,
			admin.Session(&gorm.Session{NewDB: true}).
				Exec("DELETE FROM audit_events WHERE false").Error,
			"42501", "permission denied", "console deleting audit_events")
	})

	// The guard constrains the console and nothing else: the runtime role still
	// writes the CLI's own evidence. Without this the refusals above would also
	// pass if migration 107 had simply broken every audit writer.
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

// TestAdminConsoleCannotResolveAReconciliationCase.
//
// Resolving a case is a transition of the outbound money state machine. The
// console reads those rows and must never write one — the audited resolution is
// `fiatless resolve-case`, running as the runtime role. Least privilege here is
// the database's, not the router's: no console role, and no console bug, can
// reach this table.
func TestAdminConsoleCannotResolveAReconciliationCase(t *testing.T) {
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
			// The money the case is about is equally out of reach.
			"UPDATE withdrawals SET status = 'failed' WHERE false",
			"UPDATE chain_sync_checkpoints SET halted_at = NULL WHERE false",
		} {
			requireConsoleRefusal(t,
				admin.Session(&gorm.Session{NewDB: true}).Exec(statement).Error,
				"42501", "permission denied", "console: "+statement)
		}
	})

	// The runtime role, which is what `fiatless resolve-case` runs as, does hold
	// the privilege. Otherwise the refusals above would prove only that the
	// statements are unreachable for everybody.
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := runtime.Session(&gorm.Session{NewDB: true}).
			Exec("UPDATE outbound_reconciliation_cases SET status = status WHERE false").Error; err != nil {
			t.Fatalf("runtime update of reconciliation cases: %v", err)
		}
	})
}

// TestAdminUserRolesReferenceARow.
//
// `role` was an unconstrained VARCHAR that the application compared against one
// magic string; every other value -- including a typo of the privileged one --
// stored successfully and silently meant "no privileges". A CHECK then made the
// set the database's, at three literals. Migration 19 replaces that CHECK with
// a foreign key to admin_roles, because a fourth role is now something an
// administrator creates from the console rather than something a migration
// adds. The property is unchanged and the enforcement moved: a role name that
// has no row cannot be stored, and the refusal is 23503 rather than 23514.
//
// A FRESHLY MIGRATED DATABASE HOLDS ONE ROLE. Migration 19 seeds
// `security_admin` alone -- the foreign key cannot go on while the live account
// names a role with no row -- and `observer` and `operator` are created by the
// console at boot from admin-app/seedRoles.ts. So this test writes the roles it
// needs, and asserts that the two seeded-by-the-console names are NOT yet
// storable, which is the difference between the two seeding paths made visible.
func TestAdminUserRolesReferenceARow(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	insert := func(role string) error {
		id := uuid.New()
		return db.Exec(`
			INSERT INTO admin_users (id, email, password_hash, role)
			VALUES (?, ?, 'role-set-hash', ?)
		`, id, "role-set-"+id.String()+"@example.test", role).Error
	}

	// The one role the migration seeds.
	if err := insert("security_admin"); err != nil {
		t.Fatalf("security_admin was refused: %v", err)
	}

	// A role the console creates at boot is not in the database yet.
	for _, role := range []string{"observer", "operator"} {
		requireConsoleRefusal(t, insert(role),
			"23503", "fk_admin_users_role", "console-seeded role "+role+" before boot")
	}

	// A role an administrator invents is storable the moment its row exists --
	// the whole point of the version.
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
		"superadmin", // the role this console shipped with
		"user",       // the other value the old enum offered
		"SECURITY_ADMIN",
		"security-admin",
		"opreator",
		"",
		"root",
	} {
		requireConsoleRefusal(t, insert(role),
			"23503", "fk_admin_users_role", "admin_users role "+role)
	}

	// And a stored row cannot be moved out of the set either.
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

	// A role with holders cannot be deleted out from under them: ON DELETE
	// RESTRICT, because an account naming a role that no longer exists holds no
	// permissions at all and the console would present that as a blank screen.
	//
	// 23001 (restrict_violation), NOT the 23503 every other arm here expects:
	// Postgres distinguishes a RESTRICT that fired from a reference that was
	// never satisfiable, and a test that accepted either would also pass if the
	// clause were NO ACTION. The console's own delete hook counts the holders
	// first and refuses by name, so an operator never reaches this.
	requireConsoleRefusal(t,
		db.Exec("DELETE FROM admin_roles WHERE name = 'finance'").Error,
		"23001", "fk_admin_users_role", "delete a role that accounts hold")

	// The role NAME is still a closed shape, just not a closed set: it reaches
	// the console as a URL segment and as a JSON key.
	for _, name := range []string{"Finance", "fin ance", "finance!", "1finance", "f"} {
		requireConsoleRefusal(t, db.Exec(`
			INSERT INTO admin_roles (name, label) VALUES (?, 'x')
		`, name).Error, "23514", "ck_admin_roles_name", "role name "+name)
	}

	// Permissions are opaque to the schema -- the vocabulary is code -- but the
	// SHAPE is not, because the resolver reads this column on every request.
	// `[["ok"]]` is the arm that needed `strict` in the jsonpath: lax mode
	// unwraps a nested array and sees the inner string.
	for _, permissions := range []string{
		`{}`, `["ok", 7]`, `["ok", ""]`, `"ok"`, `7`,
		`[["ok"]]`, `[["ok"], "fine"]`, `[null]`, `[true]`,
	} {
		requireConsoleRefusal(t, db.Exec(`
			INSERT INTO admin_roles (name, label, permissions) VALUES ('shapecheck', 'x', ?::jsonb)
		`, permissions).Error, "23514", "ck_admin_roles_permissions", "permissions "+permissions)
	}

	// Nothing in a freshly migrated database names a role that does not exist.
	// The foreign key is what guarantees it, so this asks the catalog whether
	// the constraint is really there rather than re-deriving what it enforces.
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

// TestConsoleRoleAdministrationSurvivesConcurrentDeletes.
//
// The console asks "would this leave anybody able to edit roles?" in
// admin-app/lockout.ts, at four doors, and refuses with a sentence an operator
// can act on. That is the message, not the enforcement: AdminForth's built-in
// "Delete checked" runs every selected record's beforeSave hook CONCURRENTLY
// (`Promise.all(selectedIds.map(...))` in configValidator.js), and each hook
// counts the administrators that existed BEFORE any of the deletes. Select both
// administrators, click once, and both hooks see the other's account standing.
// No application-level count can close that; the invariant has to be evaluated
// where the writes serialize.
//
// So migration 19 adds a statement-level trigger that counts under one advisory
// lock. This test is the proof, and it is written the only way that proves it:
// two real concurrent transactions, the second blocked on the lock until the
// first commits.
func TestConsoleRoleAdministrationSurvivesConcurrentDeletes(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	// Two accounts that administer roles, and one that does not.
	//
	// The third account is what makes this a test of the invariant rather than
	// of the exemption: with ONLY administrators in the table, deleting them all
	// empties it, and an empty console is deliberately allowed -- there is
	// nobody left to lock out and the next boot mints a bootstrap account. The
	// dangerous shape is an operator who survives with nobody able to grant.
	for _, role := range []struct{ name, permissions string }{
		// Both keys: the trigger counts an administrator as one who can open the
		// editor AND save it, matching ROLE_ADMINISTRATION_KEYS in lockout.ts.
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

	// A single statement that removes them both is refused outright.
	requireConsoleRefusal(t, db.Exec(
		"DELETE FROM admin_users WHERE id IN (?, ?)", boss, deputy).Error,
		"23514", "refusing to leave no account holding",
		"deleting every administrator in one statement")

	// And so is the concurrent version, which is the one the console can
	// actually produce. Two transactions, one account each: the second blocks on
	// the advisory lock until the first commits, then counts what it left.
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

	// The second transaction must be waiting on the lock the first holds, not
	// racing past it. Without this the test would also pass if the trigger did
	// not exist and the goroutine simply lost the race.
	waitForLockWaiter(t, db)

	if err := first.Commit().Error; err != nil {
		t.Fatalf("first commit: %v", err)
	}

	got := <-second
	requireConsoleRefusal(t, got.err,
		"23514", "refusing to leave no account holding",
		"deleting the last administrator concurrently")

	// The first delete stands; exactly one administrator remains.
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

	// Emptying the administering role is the same invariant by another door.
	requireConsoleRefusal(t, db.Exec(
		"UPDATE admin_roles SET permissions = '[]'::jsonb WHERE name = 'grantor'").Error,
		"23514", "refusing to leave no account holding",
		"emptying the last administering role")

	// The empty-console exemption: with no accounts there is nobody to lock out,
	// and the console re-mints a bootstrap account. Without this arm the seed
	// path itself would be refused on a fresh database.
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

// waitForLockWaiter blocks until some other backend is waiting on a lock, so a
// concurrency test observes contention rather than assuming it.
func waitForLockWaiter(t *testing.T, db *gorm.DB) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int64
		if err := db.Raw(`
			SELECT count(*) FROM pg_stat_activity
			 WHERE wait_event_type = 'Lock' AND state = 'active'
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

// TestConsoleRoleAdministrationMatchesTheConsolesOwnKeys.
//
// The trigger above is the only place this schema knows a permission KEY, and
// the vocabulary those keys come from is TypeScript. That is a deliberate
// single coupling -- an invariant enforced in the application is not an
// invariant at all, as the concurrent bulk delete shows -- but a coupling
// nobody checks is a coupling that drifts, and the drift is silent: rename the
// key in lockout.ts and the trigger starts counting holders of a permission
// that no longer exists, which is nobody, which refuses every change.
//
// This lives in Go rather than beside the TypeScript because the admin image
// copies only api/, custom/, resources/ and the root *.ts files, so a test in
// that suite cannot read the migrations directory: it passes on a developer's
// machine and fails the image build. Both files exist in the repository, which
// is where the Go suite runs.
func TestConsoleRoleAdministrationMatchesTheConsolesOwnKeys(t *testing.T) {
	migration := filepath.Join(testutil.MigrationsDir(t),
		"19_console_roles_carry_their_own_permissions.up.sql")
	sql, err := os.ReadFile(migration)
	if err != nil {
		t.Fatalf("read migration 19: %v", err)
	}
	declared := regexp.MustCompile(
		`administration_keys CONSTANT JSONB := '(\[[^']*\])'::jsonb`).FindSubmatch(sql)
	if declared == nil {
		t.Fatal("migration 19 no longer declares administration_keys")
	}
	var fromSQL []string
	if err := json.Unmarshal(declared[1], &fromSQL); err != nil {
		t.Fatalf("administration_keys is not a JSON array: %v", err)
	}

	// admin-app/lockout.ts, from this package's directory.
	lockout, err := os.ReadFile(filepath.Join("..", "..", "..",
		"frontend", "admin-app", "lockout.ts"))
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
		t.Fatalf("migration 19 counts %v, lockout.ts counts %v", fromSQL, fromTS)
	}
}
