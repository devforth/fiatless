package migrate_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	schemahead "github.com/devforth/fiatless/application/backend"
	"github.com/devforth/fiatless/application/backend/internal/migrate"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// By digest, as testutil.PostgresImage: a tag moves under the test.
const (
	postgres17Image = "postgres:17.12-alpine3.24@sha256:f9cf3e1f0066f0eb0c48707d864f0ac5941e9ff454a072077d97a4d278d07d73"
	postgres18Image = "postgres:18.7-alpine3.24@sha256:0115267ab5a509022df9319c77be365cef335adb71556c75f60f5360ee247e71"
)

// The first shipped migration's guard block, as the job sends it.
func baselineGuard(t *testing.T) string {
	t.Helper()
	set, err := migrate.Load(schemahead.Migrations)
	if err != nil || len(set.Steps) == 0 {
		t.Fatalf("load the shipped migrations: %d steps, %v", len(set.Steps), err)
	}
	up := set.Steps[0].Up
	start, end := strings.Index(up, "DO $guard$"), strings.Index(up, "\n$guard$;")
	if start < 0 || end < start {
		t.Fatalf("migration %s has no guard block", set.Steps[0].Name)
	}
	return up[start : end+len("\n$guard$;")]
}

// The landings find a transaction by hash alone through a (network, hash) index, which PostgreSQL 18's skip scan reads
// by the hash; 17 read the whole index once a transaction, 7.1 s for a block of 300 at 1,000,000 sweep intents.
func TestTheBaselineRefusesAServerOlderThanPostgreSQL18(t *testing.T) {
	testutil.NeedsPostgres(t)
	guard := baselineGuard(t)
	ctx := context.Background()
	container, err := tcpostgres.Run(ctx, postgres17Image,
		tcpostgres.WithDatabase("fiatless"), tcpostgres.WithUsername("postgres"), tcpostgres.WithPassword("version-guard"),
		testcontainers.WithTmpfs(map[string]string{"/var/lib/postgresql/data": "rw"}),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").
			WithOccurrence(2).WithStartupTimeout(60*time.Second)))
	if err != nil {
		t.Fatalf("start postgres 17: %v", err)
	}
	t.Cleanup(func() { _ = container.Terminate(context.Background()) })
	dsn, err := container.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	var version int
	if err := conn.QueryRow(ctx, `SELECT current_setting('server_version_num')::integer`).Scan(&version); err != nil ||
		version >= 180000 {
		t.Fatalf("premise: the old server is version %d (%v), want one below 18", version, err)
	}
	for _, statement := range []string{`CREATE ROLE fiatless_schema_owner`, `SET ROLE fiatless_schema_owner`} {
		if _, err := conn.Exec(ctx, statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	_, err = conn.Exec(ctx, guard)
	var refused *pgconn.PgError
	if !errors.As(err, &refused) || refused.Code != "0A000" ||
		!strings.Contains(refused.Message, "needs PostgreSQL 18 or newer, got 17") {
		t.Fatalf("the guard on server version %d returned %v, want the refusal naming PostgreSQL 18", version, err)
	}

	// The same guard admits the test server's release, as the schema owner every database is migrated by.
	exec(t, testutil.NewEmptyPostgresDatabase(t), guard)
}

// fiatless migrate refuses a server older than PostgreSQL 19 before it makes anything there, 18 included, which the
// baseline's own check admits; the test server's release passes the same check.
func TestTheRunnerRefusesAServerOlderThanPostgreSQL19(t *testing.T) {
	for _, server := range []struct{ release, image string }{{"17", postgres17Image}, {"18", postgres18Image}} {
		t.Run(server.release, func(t *testing.T) {
			dsn := testutil.StartPostgresRelease(t, server.image)
			out, err := migrateOn(t, dsn, schemahead.Migrations, "up")
			var refused *pgconn.PgError
			if !errors.As(err, &refused) || refused.Code != "0A000" ||
				!strings.Contains(refused.Message, "needs PostgreSQL 19 or newer, got "+server.release+".") {
				t.Fatalf("fiatless migrate up on PostgreSQL %s returned %v (output %q), want the refusal naming 19",
					server.release, err, out)
			}
			if made := value[bool](t, dsn, `SELECT to_regclass('public.schema_migrations') IS NOT NULL`); made {
				t.Fatal("the refused run made schema_migrations")
			}
		})
	}
	exec(t, testutil.NewEmptyPostgresDatabase(t), migrate.ServerFloor)
}
