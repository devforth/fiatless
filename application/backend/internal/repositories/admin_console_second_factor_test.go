package repositories_test

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// The console's TOTP replay guard, read from its source: the admin image has no migrations to test against.
func consoleSpendStepSQL(t *testing.T) string {
	t.Helper()
	source, err := os.ReadFile(filepath.Join("..", "..", "..", "frontend", "admin-app", "src", "twoFactor.ts"))
	if err != nil {
		t.Fatalf("read twoFactor.ts: %v", err)
	}
	match := regexp.MustCompile("export const SPEND_STEP_SQL = `([^`]*)`;").FindSubmatch(source)
	if match == nil {
		t.Fatal("twoFactor.ts no longer declares SPEND_STEP_SQL as a literal")
	}
	return string(match[1])
}

func TestATOTPStepIsSpentOnceAndOnlyForward(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	spend := consoleSpendStepSQL(t)
	ctx := context.Background()
	connect := func(role string) *pgx.Conn {
		conn, err := pgx.Connect(ctx, testutil.PostgresRoleDSN(t, db, role))
		if err != nil {
			t.Fatalf("connect as %s: %v", role, err)
		}
		t.Cleanup(func() { conn.Close(context.Background()) })
		return conn
	}
	account := func() uuid.UUID {
		id := uuid.New()
		if err := db.Exec(`INSERT INTO admin_users (id, email, password_hash, role)
			VALUES (?, ?, 'step-hash', 'security_admin')`, id, "step-"+id.String()+"@example.test").Error; err != nil {
			t.Fatal(err)
		}
		return id
	}
	spent := func(conn interface {
		Query(context.Context, string, ...any) (pgx.Rows, error)
	}, id uuid.UUID, step int64) bool {
		t.Helper()
		rows, err := conn.Query(ctx, spend, id, step)
		if err != nil {
			t.Fatalf("spend step %d: %v", step, err)
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		if err != nil {
			t.Fatalf("spend step %d: %v", step, err)
		}
		return len(ids) == 1
	}

	console := connect(testutil.PostgresAdminRole)
	id, other := account(), account()
	for _, attempt := range []struct {
		step int64
		want bool
		what string
	}{
		{59_000_000, true, "a first code"},
		{59_000_000, false, "the same code again"},
		{58_999_999, false, "the previous step's code"},
		{59_000_001, true, "the next step's code"},
	} {
		if got := spent(console, id, attempt.step); got != attempt.want {
			t.Fatalf("%s (step %d) spent = %t, want %t", attempt.what, attempt.step, got, attempt.want)
		}
	}
	if !spent(console, other, 59_000_000) {
		t.Fatal("another account's step was spent by the first account's codes")
	}

	// Two requests carrying one code: the second waits on the first's row lock, then finds its step spent.
	fresh := account()
	winner, err := console.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer winner.Rollback(ctx)
	if !spent(winner, fresh, 59_000_000) {
		t.Fatal("the first request did not spend the step")
	}
	loser := connect(testutil.PostgresAdminRole)
	type outcome struct {
		spent int
		err   error
	}
	result := make(chan outcome, 1)
	go func() {
		rows, err := loser.Query(ctx, spend, fresh, int64(59_000_000))
		if err != nil {
			result <- outcome{err: err}
			return
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		result <- outcome{spent: len(ids), err: err}
	}()
	// Another role sees no wait events in pg_stat_activity, so the console's own login watches.
	watch := connect(testutil.PostgresAdminRole)
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting bool
		if err := watch.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE pid = $1 AND wait_event_type = 'Lock')`, loser.PgConn().PID()).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the second request never waited for the first")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := winner.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if got := <-result; got.err != nil || got.spent != 0 {
		t.Fatalf("the second request carrying the same code spent %d rows (err %v); want none", got.spent, got.err)
	}

	_, err = connect(testutil.PostgresRuntimeRole).Exec(ctx, spend, id, int64(59_000_002))
	testutil.RequireRefusal(t, err, "42501", "permission denied for table admin_users",
		"the runtime spends a console sign-in step")
}
