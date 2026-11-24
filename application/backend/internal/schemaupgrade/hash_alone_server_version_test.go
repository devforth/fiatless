package schemaupgrade

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"fiatless/internal/testutil"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
)

const hashAloneSlug = "_a_payouts_status_change_and_a_customers_payments_read_by_key"

// By digest, as testutil.PostgresImage: a tag moves under the test.
const postgres17Image = "postgres:17.12-alpine3.24@sha256:f9cf3e1f0066f0eb0c48707d864f0ac5941e9ff454a072077d97a4d278d07d73"

// The migration's guard block, as the job sends it.
func hashAloneGuard(t *testing.T) string {
	t.Helper()
	up := migrationText(t, migrationBySlug(t, hashAloneSlug, "up"))
	start, end := strings.Index(up, "DO $guard$"), strings.Index(up, "\n$guard$;")
	if start < 0 || end < start {
		t.Fatal("the migration has no guard block")
	}
	return up[start : end+len("\n$guard$;")]
}

// R29-SCALE-PG-VERSION: the hash-alone probes (this migration's and 143's) read a (network, hash) index by PostgreSQL
// 18's skip scan; 17 read the whole index once a transaction, 7.1 s for a block of 300 at 1,000,000 sweep intents.
func TestTheHashAloneMigrationRefusesAServerOlderThanPostgreSQL18(t *testing.T) {
	testutil.NeedsPostgres(t)
	guard := hashAloneGuard(t)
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

	// The same guard admits PostgreSQL 18, as the schema owner every test database is migrated by.
	t.Cleanup(startPostgres(t))
	if err := testutil.NewPostgresDB(t).Exec(guard).Error; err != nil {
		t.Fatalf("the guard on PostgreSQL 18: %v", err)
	}
}
