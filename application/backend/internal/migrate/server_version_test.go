package migrate_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	schemahead "github.com/devforth/fiatless/application/backend"
	"github.com/devforth/fiatless/application/backend/internal/migrate"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// By digest, as testutil.PostgresImage: a tag moves under the test.
const (
	postgres17Image = "postgres:17.12-alpine3.25@sha256:6317944d81b1119052f9ebacec92ed738d545f44a543ab7898d083f9591db5e5"
	postgres18Image = "postgres:18.7-alpine3.25@sha256:28d7b78a525431923d3d0131e6c35b0daea76c6f05d764fecfadc72f6203e607"
)

// fiatless migrate refuses a server older than PostgreSQL 19 before it makes anything there; the test server's release
// passes the same check.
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
