package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The api does not start on a database whose functions, views or triggers are not the ones it ships, and names them;
// one it does not ship is named in its log and starts nothing less.
func TestAStartRefusesADatabaseWhoseDefinitionsAreNotThisBinarys(t *testing.T) {
	admin := composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
	const function, view = "functions/validate_new_history_backfill_job_asset.sql",
		"views/deposit_wallet_accepted_assets.sql"
	for _, testCase := range []struct {
		name    string
		edit    func(map[string]string)
		refused string
		logged  string
	}{
		{name: "one of another text", edit: func(recorded map[string]string) { recorded[function] = "edited" },
			refused: "another text: " + function},
		{name: "one missing", edit: func(recorded map[string]string) { delete(recorded, view) },
			refused: "missing: " + view},
		{name: "one not shipped", edit: func(recorded map[string]string) { recorded["functions/retired.sql"] = "x" },
			logged: "functions/retired.sql"},
		{name: "the shipped ones", edit: func(map[string]string) {}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			testutil.InstallSchemaDefinitions(t, admin, testCase.edit)
			cfg, err := config.LoadConfig()
			if err != nil {
				t.Fatalf("load the configuration: %v", err)
			}
			output := captureProcessOutput(t)
			application, err := New(context.Background(), cfg)
			output.restoreStreams()
			if err == nil {
				_ = application.Scheduler.Shutdown()
			}
			switch {
			case testCase.refused == "" && err != nil:
				t.Fatalf("app.New: %v", err)
			case testCase.refused != "" && (err == nil || !strings.Contains(err.Error(), testCase.refused)):
				t.Fatalf("app.New = %v, want a refusal naming %q", err, testCase.refused)
			case testCase.logged != "" && !strings.Contains(output.read(), testCase.logged):
				t.Fatalf("the start log does not name %s:\n%s", testCase.logged, output.read())
			}
		})
	}
}

// The release before the floor, by digest as testutil.PostgresImage.
const postgres18Image = "postgres:18.7-alpine3.25@sha256:28d7b78a525431923d3d0131e6c35b0daea76c6f05d764fecfadc72f6203e607"

// The api does not start on a server older than PostgreSQL 19, and names the release it found.
func TestAStartRefusesAServerOlderThanPostgreSQL19(t *testing.T) {
	composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
	server, err := pgconn.ParseConfig(testutil.StartPostgresRelease(t, postgres18Image))
	if err != nil {
		t.Fatal(err)
	}
	superuser, err := pgconn.ConnectConfig(context.Background(), server)
	if err != nil {
		t.Fatal(err)
	}
	err = superuser.Exec(context.Background(), "CREATE ROLE "+testutil.PostgresRuntimeRole+" LOGIN PASSWORD 'runtime'").Close()
	_ = superuser.Close(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DATABASE_DSN", testutil.PostgresVerifiedDSN(t, fmt.Sprintf("host=%s port=%d user=%s password=runtime dbname=%s",
		server.Host, server.Port, testutil.PostgresRuntimeRole, server.Database)))
	cfg, err := config.LoadConfig()
	if err != nil {
		t.Fatalf("load the configuration: %v", err)
	}
	application, err := New(context.Background(), cfg)
	if err == nil {
		_ = application.Scheduler.Shutdown()
	}
	var refused *pgconn.PgError
	if !errors.As(err, &refused) || refused.Code != "0A000" ||
		!strings.Contains(refused.Message, "needs PostgreSQL 19 or newer, got 18.") {
		t.Fatalf("app.New on PostgreSQL 18 = %v, want the refusal naming 19", err)
	}
}
