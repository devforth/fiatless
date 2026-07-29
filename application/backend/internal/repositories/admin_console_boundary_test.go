package repositories_test

import (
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

// TestAdminUserRolesAreAClosedSet.
//
// `role` was an unconstrained VARCHAR that the application compared against one
// magic string. Every other value — including a typo of the privileged one —
// stored successfully and silently meant "no privileges". Migration 108 makes
// the set the database's, so the three roles the console enforces are the three
// roles that can exist.
func TestAdminUserRolesAreAClosedSet(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	insert := func(role string) error {
		id := uuid.New()
		return db.Exec(`
			INSERT INTO admin_users (id, email, password_hash, role)
			VALUES (?, ?, 'role-set-hash', ?)
		`, id, "role-set-"+id.String()+"@example.test", role).Error
	}

	for _, role := range []string{"observer", "operator", "security_admin"} {
		if err := insert(role); err != nil {
			t.Fatalf("role %q was refused: %v", role, err)
		}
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
			"23514", "ck_admin_users_role", "admin_users role "+role)
	}

	// And a stored row cannot be moved out of the set either.
	id := uuid.New()
	if err := db.Exec(`
		INSERT INTO admin_users (id, email, password_hash, role)
		VALUES (?, ?, 'role-set-hash', 'observer')
	`, id, "role-set-"+id.String()+"@example.test").Error; err != nil {
		t.Fatal(err)
	}
	requireConsoleRefusal(t,
		db.Exec("UPDATE admin_users SET role = 'superadmin' WHERE id = ?", id).Error,
		"23514", "ck_admin_users_role", "escalate a stored role")

	// Nothing in a freshly migrated database sits outside the set.
	var outside int64
	if err := db.Raw(`
		SELECT count(*) FROM admin_users
		 WHERE role NOT IN ('observer', 'operator', 'security_admin')
	`).Scan(&outside).Error; err != nil {
		t.Fatal(err)
	}
	if outside != 0 {
		t.Fatalf("%d admin_users rows hold a role outside the closed set", outside)
	}
}
