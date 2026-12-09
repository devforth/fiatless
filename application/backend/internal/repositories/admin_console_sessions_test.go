package repositories_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/jackc/pgx/v5"
)

// The statements the console's session store runs, read from its source; the admin image has no migrations to test against.
func consoleSessionSQL(t *testing.T) map[string]string {
	t.Helper()
	source, err := os.ReadFile(filepath.Join("..", "..", "..", "frontend", "admin-app", "src", "sessionStore.ts"))
	if err != nil {
		t.Fatalf("read sessionStore.ts: %v", err)
	}
	block := regexp.MustCompile("(?s)export const SESSION_SQL = \\{(.*?)\\} as const;").FindSubmatch(source)
	if block == nil {
		t.Fatal("sessionStore.ts no longer declares SESSION_SQL as a literal")
	}
	statements := map[string]string{}
	for _, entry := range regexp.MustCompile("(\\w+):\\s*`([^`]*)`").FindAllSubmatch(block[1], -1) {
		statements[string(entry[1])] = string(entry[2])
	}
	for _, name := range []string{"get", "set", "sweep", "revoke", "list", "revokeAll"} {
		if strings.TrimSpace(statements[name]) == "" {
			t.Fatalf("SESSION_SQL has no %s statement", name)
		}
	}
	return statements
}

func TestTheConsoleSessionStoreRunsAsTheConsoleRoleAndKeepsEndedSessionsOut(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	sql := consoleSessionSQL(t)
	ctx := context.Background()
	connect := func(role string) *pgx.Conn {
		conn, err := pgx.Connect(ctx, testutil.PostgresRoleDSN(t, db, role))
		if err != nil {
			t.Fatalf("connect as %s: %v", role, err)
		}
		t.Cleanup(func() { conn.Close(context.Background()) })
		return conn
	}
	console := connect(testutil.PostgresAdminRole)
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := console.Exec(ctx, statement, args...); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	get := func(conn *pgx.Conn, key string) (string, bool) {
		t.Helper()
		var value string
		err := conn.QueryRow(ctx, sql["get"], key).Scan(&value)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", false
		}
		if err != nil {
			t.Fatalf("get %s: %v", key, err)
		}
		return value, true
	}
	list := func(prefix string, limit int) []string {
		t.Helper()
		rows, err := console.Query(ctx, sql["list"], prefix, limit)
		if err != nil {
			t.Fatalf("list %s: %v", prefix, err)
		}
		keys, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (string, error) {
			var key, value string
			return key, row.Scan(&key, &value)
		})
		if err != nil {
			t.Fatalf("list %s: %v", prefix, err)
		}
		return keys
	}
	stored := func(key string) int {
		t.Helper()
		var count int
		if err := console.QueryRow(ctx,
			`SELECT count(*) FROM public.admin_console_sessions WHERE key = $1`, key).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}

	// Dated by the database's clock, and read back by a fresh connection, as after a restart.
	exec(sql["set"], "session:u1:a", `{"ip":null}`, 3600.0)
	var remaining float64
	if err := console.QueryRow(ctx, `SELECT extract(epoch FROM expires_at - now())
		FROM public.admin_console_sessions WHERE key = $1`, "session:u1:a").Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining < 3590 || remaining > 3600 {
		t.Fatalf("the session expires in %.0f s by the database clock, want 3600", remaining)
	}
	if value, ok := get(connect(testutil.PostgresAdminRole), "session:u1:a"); !ok || value != `{"ip":null}` {
		t.Fatalf("a fresh connection read %q, %v; want the stored session", value, ok)
	}

	// A touch re-sends the token's whole remaining life: the value is updated, the expiry never moves later.
	exec(sql["set"], "session:u1:a", `{"ip":"1.1.1.1"}`, 86400.0)
	if value, _ := get(console, "session:u1:a"); value != `{"ip":"1.1.1.1"}` || stored("session:u1:a") != 1 {
		t.Fatalf("a second write left %d rows reading %q; want one, updated", stored("session:u1:a"), value)
	}
	if err := console.QueryRow(ctx, `SELECT extract(epoch FROM expires_at - now())
		FROM public.admin_console_sessions WHERE key = $1`, "session:u1:a").Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining > 3600 {
		t.Fatalf("a touch moved the expiry to %.0f s from now, past the first write's 3600", remaining)
	}
	exec(sql["set"], "session:u1:a", `{"ip":"1.1.1.1"}`, 60.0)
	if err := console.QueryRow(ctx, `SELECT extract(epoch FROM expires_at - now())
		FROM public.admin_console_sessions WHERE key = $1`, "session:u1:a").Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining > 60 {
		t.Fatalf("a shorter write left the expiry %.0f s away, want at most 60", remaining)
	}

	// A touch that raced the revoke must not bring the session back.
	exec(sql["revoke"], "session:u1:a")
	exec(sql["set"], "session:u1:a", `{"touched":true}`, 3600.0)
	if value, ok := get(console, "session:u1:a"); ok {
		t.Fatalf("a revoked session reads %q after a late touch", value)
	}

	exec(sql["set"], "session:u1:expired", "{}", -1.0)
	if _, ok := get(console, "session:u1:expired"); ok {
		t.Fatal("an expired session is still read as live")
	}
	exec(sql["set"], "session:u1:b", "{}", 3600.0)
	exec(sql["set"], "session:u10:c", "{}", 3600.0)
	exec(sql["set"], "session:uX:d", "{}", 3600.0)
	if got := list("session:u1:", 500); strings.Join(got, ",") != "session:u1:b" {
		t.Fatalf("sessions of u1 = %v, want only the live one, not u10's, the revoked or the expired", got)
	}
	exec(sql["sweep"])
	if stored("session:u1:expired") != 0 || stored("session:u1:b") != 1 || stored("session:u1:a") != 1 {
		t.Fatalf("after the sweep: expired=%d live=%d revoked=%d rows; want 0, 1, 1",
			stored("session:u1:expired"), stored("session:u1:b"), stored("session:u1:a"))
	}

	if got := list("session:u_:", 500); len(got) != 0 {
		t.Fatalf("the prefix session:u_: matched %v; a prefix is text, not a LIKE pattern", got)
	}
	if got := list("session:", 2); len(got) != 2 {
		t.Fatalf("a listing limited to 2 returned %v", got)
	}

	// A two-factor reset ends every session of one account, and a late touch cannot revive them.
	exec(sql["set"], "session:u1:e", "{}", 3600.0)
	exec(sql["revokeAll"], "session:u1:", "")
	if got := list("session:u1:", 500); len(got) != 0 {
		t.Fatalf("after revoking all of u1's sessions, %v are still live", got)
	}
	if _, ok := get(console, "session:u10:c"); !ok {
		t.Fatal("revoking u1's sessions ended u10's")
	}
	exec(sql["set"], "session:u1:e", `{"touched":true}`, 3600.0)
	if value, ok := get(console, "session:u1:e"); ok {
		t.Fatalf("a session revoked with its account reads %q after a late touch", value)
	}

	// A password change keeps the one session it names: the editor's own.
	exec(sql["set"], "session:u10:kept", "{}", 3600.0)
	exec(sql["revokeAll"], "session:u10:", "session:u10:kept")
	if got := list("session:u10:", 500); strings.Join(got, ",") != "session:u10:kept" {
		t.Fatalf("after revoking u10's sessions but one, %v are live; want only the kept one", got)
	}

	_, err := connect(testutil.PostgresRuntimeRole).Exec(ctx, sql["get"], "session:u1:b")
	testutil.RequireRefusal(t, err, "42501", "permission denied for table admin_console_sessions",
		"the runtime reads a console session")
}
