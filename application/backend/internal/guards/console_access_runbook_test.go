package guards

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The access page's SQL block that starts at marker, through COMMIT, with psql's :'name' variables filled in.
func consoleAccessSQL(t *testing.T, marker string, vars map[string]string) string {
	t.Helper()
	runbook, err := os.ReadFile(filepath.Join(operatorPages, "run", "access.md"))
	if err != nil {
		t.Fatal(err)
	}
	start := strings.Index(string(runbook), marker)
	block, _, found := strings.Cut(string(runbook)[max(start, 0):], "COMMIT;")
	if start < 0 || !found {
		t.Fatalf("the access page has no SQL block starting %q", marker)
	}
	sql := block + "COMMIT;"
	for name, value := range vars {
		sql = strings.ReplaceAll(sql, ":'"+name+"'", "'"+strings.ReplaceAll(value, "'", "''")+"'")
	}
	if regexp.MustCompile(`:'[A-Za-z_]\w*'`).MatchString(sql) {
		t.Fatalf("the block starting %q names a psql variable the test does not set:\n%s", marker, sql)
	}
	return sql
}

// Each door, run as the access page says (the console's own role), restores what it names and leaves its audit row.
func TestTheConsoleAccessRunbookDoorsWorkAsTheConsoleRole(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	owner := uuid.New()
	// Full access saved away, and the last security admin locked out with two live sessions.
	testutil.MustExec(t, db, `UPDATE admin_roles SET permissions = '["admin_roles:list"]' WHERE name = 'security_admin'`)
	testutil.MustExec(t, db, `INSERT INTO admin_users (id, email, password_hash, role, twofa_secret)
		VALUES (?, 'owner@example.com', 'old-hash', 'security_admin', 'LOSTSECRET')`, owner)
	testutil.MustExec(t, db, `INSERT INTO admin_console_sessions (key, value, expires_at) VALUES
		(?, '{}', now() + interval '1 hour'), (?, '{}', now() + interval '1 hour'), ('session:someone-else:s', '{}', now() + interval '1 hour')`,
		"session:"+owner.String()+":a", "session:"+owner.String()+":b")

	// An AI client connection of the account, and one of another account that no door may end.
	other := uuid.New()
	testutil.MustExec(t, db, `INSERT INTO admin_users (id, email, password_hash, role)
		VALUES (?, 'other@example.com', 'other-hash', 'security_admin')`, other)
	connect := func(user uuid.UUID, name, hash string) {
		testutil.MustExec(t, db, `INSERT INTO mcp_connections (id, name, secret_hash, user_id) VALUES (?, ?, ?, ?)`,
			uuid.New(), name, strings.Repeat(hash, 64), user)
	}
	connect(owner, "laptop", "a")
	connect(other, "desk", "b")

	// The e-mail as an operator may type it: the console keeps it in lower case, and the doors match it so.
	vars := map[string]string{"operator": "o'brien", "email": "Owner@Example.COM", "hash": "0454c393:23e9f411"}
	testutil.WithPostgresRole(t, db, testutil.PostgresAdminRole, func(console *gorm.DB) {
		for _, marker := range []string{"-- restore full access", "-- reset a second factor", "-- set a password"} {
			if marker == "-- set a password" {
				// A sign-in and a connection after the reset: the new password must end them too.
				testutil.MustExec(t, db, `INSERT INTO admin_console_sessions (key, value, expires_at)
					VALUES (?, '{}', now() + interval '1 hour')`, "session:"+owner.String()+":c")
				connect(owner, "phone", "c")
			}
			testutil.MustExec(t, console, consoleAccessSQL(t, marker, vars))
			var kept, signedIn int64
			if err := db.Raw(`SELECT count(*) FROM mcp_connections WHERE user_id = ?`, owner).Scan(&kept).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Raw(`SELECT count(*) FROM admin_console_sessions WHERE starts_with(key, ?) AND revoked_at IS NULL`,
				"session:"+owner.String()+":").Scan(&signedIn).Error; err != nil {
				t.Fatal(err)
			}
			if marker != "-- restore full access" && (kept != 0 || signedIn != 0) {
				t.Errorf("the door %q left %d of the account's AI client connections and %d of its sessions", marker, kept, signedIn)
			}
		}
	})
	var connections []string
	if err := db.Raw(`SELECT name FROM mcp_connections ORDER BY name`).Scan(&connections).Error; err != nil {
		t.Fatal(err)
	}
	if strings.Join(connections, ",") != "desk" {
		t.Errorf("AI client connections after the doors = %v, want only another account's", connections)
	}

	var permissions, secret, hash string
	if err := db.Raw(`SELECT permissions::text FROM admin_roles WHERE name = 'security_admin'`).Scan(&permissions).Error; err != nil {
		t.Fatal(err)
	}
	if permissions != `["*"]` {
		t.Errorf("security_admin holds %s after the restore, want [\"*\"]", permissions)
	}
	if err := db.Raw(`SELECT coalesce(twofa_secret, ''), password_hash FROM admin_users WHERE id = ?`, owner).
		Row().Scan(&secret, &hash); err != nil {
		t.Fatal(err)
	}
	if secret != "" || hash != "0454c393:23e9f411" {
		t.Errorf("after the reset and the new password: factor %q, hash %q", secret, hash)
	}
	var live []string
	if err := db.Raw(`SELECT key FROM admin_console_sessions WHERE revoked_at IS NULL ORDER BY key`).Scan(&live).Error; err != nil {
		t.Fatal(err)
	}
	if strings.Join(live, ",") != "session:someone-else:s" {
		t.Errorf("live sessions after the doors = %v, want only another account's", live)
	}
	var audits []struct {
		Action   string `gorm:"column:action"`
		TargetID string `gorm:"column:target_id"`
	}
	// The console's role records people as admin_user only; the metadata names the database door.
	if err := db.Raw(`SELECT action, target_id FROM audit_events WHERE actor_type = 'admin_user' AND actor_id = 'o''brien'
		AND metadata->>'via' = 'database' ORDER BY occurred_at, action`).Scan(&audits).Error; err != nil {
		t.Fatal(err)
	}
	want := []string{"admin_console.admin_roles.edit security_admin", "admin_console.admin_users.twofa_reset " + owner.String(),
		"admin_console.admin_users.edit " + owner.String()}
	var got []string
	for _, audit := range audits {
		got = append(got, audit.Action+" "+audit.TargetID)
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("audit rows = %v, want %v", got, want)
	}
}
