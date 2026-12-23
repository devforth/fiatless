package guards

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/testcontainers/testcontainers-go"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
)

// The demo stack's role bootstrap runs again on a database that outlived it, where someone granted the
// application roles CREATE or TEMPORARY themselves. Revoking PUBLIC's privileges alone left those grants. It also gives
// the console's role its statement_timeout there, and turns its JIT off.
func TestTheRoleBootstrapTakesBackWhatARoleWasGrantedOnAReusedDatabase(t *testing.T) {
	testutil.NeedsPostgres(t)
	const password = "role-bootstrap-test-password"
	ctx := context.Background()
	// Its own server: the bootstrap resets the cluster-wide roles every suite on a shared server logs in as.
	container, err := tcpostgres.Run(ctx, testutil.PostgresImage,
		tcpostgres.WithDatabase("postgres"), tcpostgres.WithUsername("bootstrap"), tcpostgres.WithPassword(password),
		testcontainers.WithTmpfs(map[string]string{"/var/lib/postgresql": "rw"}),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").
			WithOccurrence(2).WithStartupTimeout(60*time.Second)))
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	t.Cleanup(func() { _ = container.Terminate(context.Background()) })
	script, err := filepath.Abs(filepath.Join("..", "..", "..", "deploy", "bootstrap-db-roles.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if err := container.CopyFileToContainer(ctx, script, "/tmp/bootstrap.sh", 0o644); err != nil {
		t.Fatal(err)
	}
	bootstrap := func() {
		t.Helper()
		code, output, err := container.Exec(ctx, []string{"sh", "/tmp/bootstrap.sh"}, tcexec.Multiplexed(),
			tcexec.WithEnv([]string{"FIATLESS_ALLOW_LOCAL_ROLE_BOOTSTRAP=true", "FIATLESS_SCHEMA_OWNER_PASSWORD=" + password,
				"FIATLESS_RUNTIME_PASSWORD=" + password, "FIATLESS_ADMIN_PASSWORD=" + password, "POSTGRES_DB=fiatless",
				"PGUSER=bootstrap", "PGPASSWORD=" + password}))
		if err != nil || code != 0 {
			text, _ := io.ReadAll(output)
			t.Fatalf("the bootstrap: exit %d, %v\n%s", code, err, text)
		}
	}
	host, err := container.Host(ctx)
	if err != nil {
		t.Fatal(err)
	}
	port, err := container.MappedPort(ctx, "5432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	connect := func(user string) *pgx.Conn {
		t.Helper()
		conn, err := pgx.Connect(ctx, "host="+host+" port="+port.Port()+" user="+user+" password="+password+
			" dbname=fiatless sslmode=disable")
		if err != nil {
			t.Fatalf("connect as %s: %v", user, err)
		}
		t.Cleanup(func() { _ = conn.Close(context.Background()) })
		return conn
	}
	probes := map[string]string{
		"a temporary table":            `CREATE TEMPORARY TABLE probe (id integer)`,
		"a table in the public schema": `CREATE TABLE public.probe (id integer)`,
		"a schema":                     `CREATE SCHEMA probe`,
	}
	// Each probe as the role, rolled back: SQLSTATE 42501 is the refusal, nil means the role may.
	probe := func(role, statement string) error {
		t.Helper()
		tx, err := connect(role).Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		_, err = tx.Exec(ctx, statement)
		return err
	}

	bootstrap()
	superuser := connect("bootstrap")
	for _, statement := range []string{
		`GRANT CREATE, TEMPORARY ON DATABASE fiatless TO fiatless_runtime, fiatless_admin`,
		`GRANT CREATE ON SCHEMA public TO fiatless_runtime, fiatless_admin`,
		// As an install made before the script set it.
		`ALTER ROLE fiatless_admin RESET statement_timeout`,
		// PostgreSQL 19's own default is off, which would pass for the role's setting.
		`ALTER ROLE fiatless_admin SET jit = on`,
	} {
		if _, err := superuser.Exec(ctx, statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	for _, role := range []string{testutil.PostgresRuntimeRole, testutil.PostgresAdminRole} {
		for name, statement := range probes {
			if err := probe(role, statement); err != nil {
				t.Fatalf("premise: granted, %s still cannot create %s: %v", role, name, err)
			}
		}
	}

	bootstrap()
	for _, role := range []string{testutil.PostgresRuntimeRole, testutil.PostgresAdminRole} {
		for name, statement := range probes {
			var refused *pgconn.PgError
			if err := probe(role, statement); !errors.As(err, &refused) || refused.Code != "42501" {
				t.Errorf("after the bootstrap ran again, %s creating %s returned %v, want SQLSTATE 42501", role, name, err)
			}
		}
		if _, err := connect(role).Exec(ctx, `SELECT 1`); err != nil {
			t.Errorf("after the bootstrap ran again, %s cannot connect: %v", role, err)
		}
	}
	// The console's reads end; the api's lanes keep their own deadlines.
	for role, want := range map[string]string{testutil.PostgresAdminRole: "1min", testutil.PostgresRuntimeRole: "0"} {
		var timeout string
		if err := connect(role).QueryRow(ctx, `SHOW statement_timeout`).Scan(&timeout); err != nil || timeout != want {
			t.Errorf("after the bootstrap ran again, %s signs in with statement_timeout %q (%v), want %s", role, timeout, err, want)
		}
	}
	var jit string
	if err := connect(testutil.PostgresAdminRole).QueryRow(ctx, `SHOW jit`).Scan(&jit); err != nil || jit != "off" {
		t.Errorf("after the bootstrap ran again, the console signs in with jit %q (%v), want off", jit, err)
	}
}
