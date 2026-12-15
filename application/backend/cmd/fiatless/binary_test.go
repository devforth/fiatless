package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	schemahead "github.com/devforth/fiatless/application/backend"
	"github.com/devforth/fiatless/application/backend/internal/migrate"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/jackc/pgx/v5"
	"gorm.io/gorm"
)

// One run of the binary as an operator starts it; a server run is stopped once until is in its output.
func runFiatless(t *testing.T, env []string, until string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], args...)
	// Every network needs a webhook key; a test without one sends it empty, as exec keeps a name's last value.
	child.Env = append([]string{childEnv + "=1", "PATH=" + os.Getenv("PATH"),
		"WEBHOOK_SIGNING_KEY=" + strings.Repeat("A", 43)}, env...)
	output := &lockedBuffer{}
	child.Stdout, child.Stderr = output, output
	if err := child.Start(); err != nil {
		t.Fatalf("start the process: %v", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- child.Wait() }()
	for {
		select {
		case err := <-exited:
			return output.String(), err
		case <-time.After(20 * time.Millisecond):
		}
		if until != "" && strings.Contains(output.String(), until) {
			_ = child.Process.Kill()
			<-exited
			return output.String(), nil
		}
	}
}

func runtimeDSN(t *testing.T, admin *gorm.DB) string {
	t.Helper()
	return "DATABASE_DSN=" + testutil.PostgresVerifiedRoleDSN(t, admin, testutil.PostgresRuntimeRole)
}

// As the production job runs: the schema owner's URL in the file its _FILE twin names, none on the process list, takes a
// fresh database to the binary's head; the URL in both places is refused.
func TestTheMigrateJobTakesItsURLFromAFileAndMigratesAFreshDatabase(t *testing.T) {
	dsn := testutil.NewEmptyPostgresDatabase(t)
	verified := testutil.PostgresVerifiedDSN(t, dsn)
	parsed, err := pgx.ParseConfig(verified)
	if err != nil || parsed.Password == "" {
		t.Fatalf("premise: the verified DSN names a password (%v)", err)
	}
	file := filepath.Join(t.TempDir(), "database-url")
	if err := os.WriteFile(file, []byte(verified+"\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	fromFile := migrate.DatabaseSetting + "_FILE=" + file
	output, err := runFiatless(t, []string{fromFile, migrate.DatabaseSetting + "=host=elsewhere.invalid"}, "",
		"migrate", "up")
	if err == nil || !strings.Contains(output, "are both set") {
		t.Fatalf("the URL in both places exited %v, want it refused:\n%s", err, output)
	}
	output, err = runFiatless(t, []string{fromFile}, "", "migrate", "up")
	if err != nil || strings.Contains(output, parsed.Password) {
		t.Fatalf("migrate up with the URL in a file exited %v:\n%s", err, output)
	}
	conn, err := pgx.Connect(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	var version int64
	var dirty bool
	if err := conn.QueryRow(context.Background(), `SELECT version, dirty FROM public.schema_migrations`).
		Scan(&version, &dirty); err != nil || uint64(version) != schemahead.Version || dirty {
		t.Fatalf("the database is at version %d (dirty %v, %v), want the binary's head %d", version, dirty, err,
			schemahead.Version)
	}
}
