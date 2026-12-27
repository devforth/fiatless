package migrate_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	schemahead "github.com/devforth/fiatless/application/backend"
	"github.com/devforth/fiatless/application/backend/internal/migrate"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

func files(pairs ...string) fstest.MapFS {
	set := fstest.MapFS{}
	for i := 0; i < len(pairs); i += 2 {
		set[pairs[i]] = &fstest.MapFile{Data: []byte(pairs[i+1])}
	}
	return set
}

func with(base fstest.MapFS, pairs ...string) fstest.MapFS {
	set := maps.Clone(base)
	maps.Copy(set, files(pairs...))
	return set
}

// fiatless migrate as the deploy job runs it, on a test database: over sslmode=verify-full, which it requires.
func migrateOn(t *testing.T, dsn string, fsys fs.FS, words ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := migrateTo(t, dsn, fsys, &out, words...)
	return out.String(), err
}

func migrateTo(t *testing.T, dsn string, fsys fs.FS, out io.Writer, words ...string) error {
	t.Helper()
	return migrate.Main(context.Background(), fsys, out,
		append([]string{"-database", testutil.PostgresVerifiedDSN(t, dsn)}, words...))
}

func mustMigrate(t *testing.T, dsn string, fsys fs.FS, words ...string) string {
	t.Helper()
	out, err := migrateOn(t, dsn, fsys, words...)
	if err != nil {
		t.Fatalf("migrate %v: %v\n%s", words, err, out)
	}
	return out
}

func value[T any](t *testing.T, dsn, query string, args ...any) T {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	var got T
	if err := conn.QueryRow(context.Background(), query, args...).Scan(&got); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return got
}

func exec(t *testing.T, dsn, statement string) {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(context.Background(), statement); err != nil {
		t.Fatalf("%s: %v", statement, err)
	}
}

const versionRows = `SELECT coalesce(string_agg(version || ' ' || dirty, ','), '') FROM public.schema_migrations`

func TestLoadReadsTheMigrationsAndTheDefinitionsInTheirOrder(t *testing.T) {
	set, err := migrate.Load(files(
		"2_b.up.sql", "CREATE TABLE b ();",
		"1_a.up.sql", "CREATE TABLE a ();",
		"CHECKSUMS.txt", "not a migration",
		"definitions/functions/stamp.sql", "-- f\nCREATE OR REPLACE TRIGGER a_stamp BEFORE INSERT ON public.a FOR EACH ROW "+
			"EXECUTE FUNCTION public.stamp();\nDROP TRIGGER IF EXISTS b_stamp ON public.b;\nCREATE CONSTRAINT TRIGGER b_stamp\n"+
			"    AFTER UPDATE OF id\n    ON public.b DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.stamp();",
		"definitions/views/a_view.sql", "-- v",
		"definitions/functions/answer.sql", "-- f2",
		"definitions/README.md", "the layout",
	))
	if err != nil {
		t.Fatal(err)
	}
	var steps []string
	for _, step := range set.Steps {
		steps = append(steps, step.Name)
	}
	if !slices.Equal(steps, []string{"1_a", "2_b"}) {
		t.Fatalf("steps = %v, want 1_a, then 2_b", steps)
	}
	var paths []string
	for _, definition := range set.Definitions {
		paths = append(paths, definition.Path)
	}
	want := []string{"functions/answer.sql", "functions/stamp.sql", "views/a_view.sql"}
	if !slices.Equal(paths, want) {
		t.Fatalf("definitions = %v, want %v", paths, want)
	}
	sum := sha256.Sum256([]byte("-- f2"))
	if set.Definitions[0].Checksum != hex.EncodeToString(sum[:]) || set.Definitions[0].Object != "answer" ||
		len(set.Definitions[0].Triggers) != 0 {
		t.Fatalf("functions/answer.sql loaded as %+v", set.Definitions[0])
	}
	if got := set.Definitions[1].Triggers; !slices.Equal(got, []migrate.Trigger{{Name: "a_stamp", Table: "a"},
		{Name: "b_stamp", Table: "b"}}) {
		t.Fatalf("functions/stamp.sql makes triggers %+v, want a_stamp on a and b_stamp on b", got)
	}
}

func TestLoadRefusesWhatItCouldNotApplyOrDrop(t *testing.T) {
	const layout = "want functions/ or views/<name>.sql"
	for name, c := range map[string]struct {
		set  fstest.MapFS
		want string
	}{
		"a trigger file":         {files("definitions/triggers/a_stamp.sql", "--"), "the file of the function it runs"},
		"a kind that is none":    {files("definitions/procedures/answer.sql", "--"), layout},
		"a name not lower case":  {files("definitions/functions/Answer.sql", "--"), layout},
		"a nested definition":    {files("definitions/functions/ledger/answer.sql", "--"), layout},
		"a loose definition":     {files("definitions/answer.sql", "--"), layout},
		"two names, one version": {files("5_a.up.sql", "--", "5_b.up.sql", "--"), "share version 5"},
		"a down file": {files("7_a.up.sql", "--", "7_a.down.sql", "--"),
			"migration 7_a.down.sql: want <version>_<name>.up.sql"},
		"a migration with no version": {files("a.up.sql", "--"), "migration a.up.sql: want <version>_<name>.up.sql"},
		// It would commit the step before its version.
		"a migration that commits": {files("7_a.up.sql", "SELECT 1;\ncommit;"),
			"migration 7_a.up.sql: fiatless migrate runs a file and its version in one transaction"},
	} {
		if _, err := migrate.Load(c.set); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want a refusal saying %q", name, err, c.want)
		}
	}
}

// Read from pg_locks while golang-migrate v4.19.1 applied a migration to a database named bwmig_probe, 2026-11-26.
func TestTheLockIsTheOneGolangMigrateTakes(t *testing.T) {
	if got := migrate.LockKey("bwmig_probe"); got != 1251553933 {
		t.Fatalf("lockKey(bwmig_probe) = %d, want golang-migrate's 1251553933", got)
	}
}

func TestTheCommandWordsParse(t *testing.T) {
	for _, words := range [][]string{nil, {"up"}, {"version"}} {
		if _, err := migrate.ParseCommand(words); err != nil {
			t.Errorf("%q: %v", words, err)
		}
	}
	for _, words := range []string{"down 1", "down -all", "force 2", "goto 3", "up 2"} {
		if _, err := migrate.ParseCommand(strings.Fields(words)); err == nil ||
			!strings.Contains(err.Error(), "unknown migrate command") {
			t.Errorf("%q: %v, want it refused as unknown", words, err)
		}
	}
}

// Every account on the host reads a process's arguments: with -database left out, the URL comes from the environment
// (or the file its _FILE twin names, which the binary reads first), and one left out of both is named.
func TestTheDatabaseURLComesFromTheEnvironmentWhenTheFlagIsLeftOut(t *testing.T) {
	dsn := testutil.NewEmptyPostgresDatabase(t)
	t.Setenv(migrate.DatabaseSetting, "")
	var out bytes.Buffer
	if err := migrate.Main(context.Background(), twoTables, &out, []string{"up"}); err == nil ||
		!strings.Contains(err.Error(), migrate.DatabaseSetting+" or its _FILE, or -database") {
		t.Fatalf("no URL anywhere: %v, want both ways to give it named", err)
	}
	t.Setenv(migrate.DatabaseSetting, testutil.PostgresVerifiedDSN(t, dsn))
	if err := migrate.Main(context.Background(), twoTables, &out, []string{"up"}); err != nil {
		t.Fatalf("migrate up from the environment: %v\n%s", err, out.String())
	}
	if version := value[int64](t, dsn, `SELECT version FROM public.schema_migrations`); version != 2 {
		t.Fatalf("the database is at version %d, want 2", version)
	}
}

// A parse error can quote the value it could not parse, the password with it.
func TestAMalformedDatabaseValueIsRefusedWithoutBeingEchoed(t *testing.T) {
	var out bytes.Buffer
	err := migrate.Main(context.Background(), files("1_a.up.sql", "--"), &out,
		[]string{"-database", "postgres://owner:hunter2@db.invalid:port/fiatless"})
	if err == nil || strings.Contains(err.Error()+out.String(), "hunter2") {
		t.Fatalf("err = %v, output %q: want a refusal that does not show the password", err, out.String())
	}
}

// pgx's connect error quotes the URL's host, user and database as written, where a pasted password may sit.
func TestAFailedConnectNamesTheSettingButNeverWhatTheURLHolds(t *testing.T) {
	const pasted = "zz36pastedpassword"
	for _, test := range []struct{ name, env, flag, want string }{
		{"a host that does not resolve", "postgres://fiatless_schema_owner@db" + pasted +
			".invalid:5432/fiatless?sslmode=verify-full", "",
			"connect to the database: " + migrate.DatabaseSetting + "'s host does not resolve: correct it"},
		{"a port nothing listens on", "", "postgres://" + pasted + "@127.0.0.1:1/" + pasted + "?sslmode=verify-full",
			"): start it, or correct -database's host and port"},
		{"a CA bundle it cannot read", "", "postgres://" + pasted + "@db.invalid/fiatless?sslmode=verify-full&" +
			"sslrootcert=/nonexistent/" + pasted, "names an sslrootcert, sslcert or sslkey file fiatless cannot read"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(migrate.DatabaseSetting, test.env)
			args := []string{"up"}
			if test.flag != "" {
				args = []string{"-database", test.flag, "up"}
			}
			var out bytes.Buffer
			err := migrate.Main(context.Background(), files("1_a.up.sql", "--"), &out, args)
			if err == nil || !strings.Contains(err.Error(), test.want) || strings.Contains(err.Error()+out.String(), pasted) {
				t.Fatalf("err = %v, want %q and nothing the URL holds", err, test.want)
			}
		})
	}
}

// As the api's: the schema owner's session can rewrite every rule, so it checks the server's certificate and name, or
// stays on a unix socket. A refused connection reaches nothing and shows no password.
func TestTheDatabaseConnectionMustVerifyTheServerOrStayOnAUnixSocket(t *testing.T) {
	t.Parallel()
	plain := testutil.NewEmptyPostgresDatabase(t)
	parsed, err := pgx.ParseConfig(plain)
	if err != nil || parsed.Password == "" || !strings.Contains(plain, "sslmode=disable") {
		t.Fatalf("premise: the test database's DSN names a password and sslmode=disable (%v)", err)
	}
	const refusal, fallbacks = "the database connection must use sslmode=verify-full, or a unix socket",
		"the database connection fallbacks must use sslmode=verify-full, or a unix socket"
	for mode, want := range map[string]string{"": refusal, "sslmode=disable": refusal, "sslmode=allow": refusal,
		"sslmode=prefer": refusal, "sslmode=require": refusal, "sslmode=verify-ca": refusal,
		// A socket first, then a host over the network without TLS.
		"sslmode=disable host=/nonexistent,127.0.0.1": fallbacks} {
		dsn := strings.Replace(plain, "sslmode=disable", mode, 1)
		var out bytes.Buffer
		err := migrate.Main(context.Background(), twoTables, &out, []string{"-database", dsn})
		if err == nil || err.Error() != want || strings.Contains(err.Error()+out.String(), parsed.Password) {
			t.Errorf("%q: %v, want %q without the password", mode, err, want)
		}
	}
	if value[bool](t, plain, `SELECT to_regclass('public.schema_migrations') IS NOT NULL`) {
		t.Fatal("a refused connection migrated the database")
	}
	var out bytes.Buffer
	socket := "host=/nonexistent user=fiatless_schema_owner dbname=fiatless sslmode=disable"
	if err := migrate.Main(context.Background(), twoTables, &out, []string{"-database", socket}); err == nil ||
		!strings.HasPrefix(err.Error(), "connect to the database:") {
		t.Fatalf("a unix socket without TLS: %v, want it admitted and its connection tried", err)
	}
}

func TestTheBinaryShipsEveryMigrationOnDisk(t *testing.T) {
	set, err := migrate.Load(schemahead.Migrations)
	if err != nil {
		t.Fatal(err)
	}
	ups, err := filepath.Glob(filepath.Join(testutil.MigrationsDir(t), "*.up.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if len(set.Steps) != len(ups) || len(ups) == 0 || uint64(set.Head()) != schemahead.Version {
		t.Fatalf("the binary ships %d migrations up to %d; disk holds %d, schemahead.Version is %d",
			len(set.Steps), set.Head(), len(ups), schemahead.Version)
	}
}

var twoTables = files(
	"1_a.up.sql", "CREATE TABLE public.a (id int);",
	"2_b.up.sql", "CREATE TABLE public.b (id int);",
)

func TestUpAppliesEachMigrationOnceAndRecordsItsVersion(t *testing.T) {
	t.Parallel()
	dsn := testutil.NewEmptyPostgresDatabase(t)
	out := mustMigrate(t, dsn, twoTables)
	if !strings.Contains(out, "applied 1_a") || !strings.Contains(out, "applied 2_b") {
		t.Fatalf("first up said %q", out)
	}
	if got := value[string](t, dsn, versionRows); got != "2 false" {
		t.Fatalf("schema_migrations = %q, want one row 2 false", got)
	}
	if out := mustMigrate(t, dsn, twoTables); !strings.Contains(out, "no change: the schema is at version 2") {
		t.Fatalf("second up said %q", out)
	}
	if got := mustMigrate(t, dsn, twoTables, "version"); got != "2\n" {
		t.Fatalf("version printed %q", got)
	}
}

// Refused in its last statement, at its version row, or by what PostgreSQL runs in no transaction, a migration leaves
// neither what it made nor a version, and the next run applies it.
func TestAFailedMigrationLeavesNothingAndTheNextRunAppliesIt(t *testing.T) {
	t.Parallel()
	dsn := testutil.NewEmptyPostgresDatabase(t)
	for last, want := range map[string]string{
		"SELECT no_such_column FROM public.a;":                                                 `2_b.up.sql, line 2: ERROR: column "no_such_column" does not exist`,
		"ALTER TABLE public.schema_migrations ADD CONSTRAINT at_most_one CHECK (version < 2);": "at_most_one",
		"CREATE INDEX CONCURRENTLY b_id ON public.b (id);": "2_b.up.sql: ERROR: CREATE INDEX CONCURRENTLY cannot run " +
			"inside a transaction block",
	} {
		_, err := migrateOn(t, dsn, with(twoTables, "2_b.up.sql", "CREATE TABLE public.b (id int);\n"+last))
		if err == nil || !strings.HasPrefix(err.Error(), "version 2 is not applied: ") || !strings.Contains(err.Error(), want) {
			t.Fatalf("up = %v, want the version and %q", err, want)
		}
		if got := value[string](t, dsn, versionRows); got != "1 false" {
			t.Fatalf("%s: schema_migrations = %q, want version 1, the last one applied", last, got)
		}
		if value[bool](t, dsn, `SELECT to_regclass('public.b') IS NOT NULL`) {
			t.Fatalf("%s: the failed migration left its table", last)
		}
	}
	mustMigrate(t, dsn, twoTables)
	if got := value[string](t, dsn, versionRows); got != "2 false" {
		t.Fatalf("schema_migrations = %q after the corrected up, want 2 false", got)
	}
}

// A running api can deadlock a migration, which PostgreSQL rolls back whole: it runs again, a few times. Any other
// refusal ends the run at once.
func TestAMigrationRolledBackByADeadlockRunsAgain(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		code, version  string
		refusals, runs int
	}{
		"twice":           {"40P01", "2 false", 2, 3},
		"every time":      {"40P01", "1 false", 1000, 10},
		"another refusal": {"40001", "1 false", 2, 1},
	} {
		t.Run(name, func(t *testing.T) {
			dsn := testutil.NewEmptyPostgresDatabase(t)
			// nextval outlives the rollback, so it counts the file's runs.
			out, err := migrateOn(t, dsn, files("1_a.up.sql", "CREATE SEQUENCE public.runs;", "2_b.up.sql", fmt.Sprintf(
				"CREATE TABLE public.c (id int);\nDO $$ BEGIN IF nextval('public.runs') <= %d THEN RAISE EXCEPTION 'refused' "+
					"USING ERRCODE = '%s'; END IF; END $$;", tc.refusals, tc.code)))
			if (err != nil) != (tc.version == "1 false") {
				t.Errorf("up = %v, want the version %s", err, tc.version)
			}
			if got := value[string](t, dsn, versionRows); got != tc.version {
				t.Errorf("schema_migrations = %q, want %q", got, tc.version)
			}
			if got := value[int](t, dsn, `SELECT last_value FROM public.runs`); got != tc.runs {
				t.Errorf("the file ran %d times, want %d", got, tc.runs)
			}
			if got := strings.Count(out, "2_b.up.sql deadlocked with another session: running it again"); got != tc.runs-1 {
				t.Errorf("the job told of %d reruns, want %d\n%s", got, tc.runs-1, out)
			}
		})
	}
}

const (
	stampFunction = `CREATE OR REPLACE FUNCTION public.stamp() RETURNS trigger LANGUAGE plpgsql AS
$$ BEGIN NEW.id := 7; RETURN NEW; END $$;`
	stampTrigger = `CREATE OR REPLACE TRIGGER a_stamp BEFORE INSERT ON public.a FOR EACH ROW EXECUTE FUNCTION public.stamp();`
)

var withDefinitions = with(twoTables,
	"definitions/functions/stamp.sql", stampFunction+"\n"+stampTrigger,
	"definitions/views/a_ids.sql", `CREATE OR REPLACE VIEW public.a_ids AS SELECT id FROM public.a;`,
)

// The previous release's image runs the migrate job too when the deploy is rolled back to it.
func TestAnOlderBinaryLeavesANewerSchemaAsItIs(t *testing.T) {
	t.Parallel()
	dsn := testutil.NewEmptyPostgresDatabase(t)
	mustMigrate(t, dsn, withDefinitions)
	older := files("1_a.up.sql", "CREATE TABLE public.a (id int);")
	if out := mustMigrate(t, dsn, older); !strings.Contains(out, "newer than this binary's 1: nothing applied") {
		t.Fatalf("an older binary's up said %q", out)
	}
	if got := value[int](t, dsn, `SELECT count(*) FROM public.schema_definitions`); got != 2 {
		t.Fatalf("the older binary left %d of the newer release's 2 definitions recorded", got)
	}
	if !value[bool](t, dsn, `SELECT to_regclass('public.a_ids') IS NOT NULL`) {
		t.Fatal("the older binary dropped a definition of the newer release")
	}
}

// The baseline holds every table of its version, so nothing leads to it from an older one.
func TestADatabaseBelowTheBaselineIsRefused(t *testing.T) {
	t.Parallel()
	dsn := testutil.NewEmptyPostgresDatabase(t)
	mustMigrate(t, dsn, files("246_a.up.sql", "CREATE TABLE public.a (id int);"))
	_, err := migrateOn(t, dsn, schemahead.Migrations)
	if want := "the schema is at version 246, and this release upgrades from version 247 on: start with a new " +
		"database (see https://fiatless.devforth.io/operate/install/deploy#new-database)"; err == nil || err.Error() != want {
		t.Fatalf("up = %v, want %q", err, want)
	}
	if got := value[string](t, dsn, versionRows); got != "246 false" {
		t.Fatalf("schema_migrations = %q after the refusal, want 246 false", got)
	}
}

const answer = `SELECT public.answer()`

func TestADefinitionIsAppliedOnceAndAgainOnlyWhenItsFileChanges(t *testing.T) {
	t.Parallel()
	dsn := testutil.NewEmptyPostgresDatabase(t)
	definition := func(n string) fstest.MapFS {
		return with(twoTables, "definitions/functions/answer.sql",
			"CREATE OR REPLACE FUNCTION public.answer() RETURNS int LANGUAGE sql AS $$ SELECT "+n+" $$;")
	}
	if out := mustMigrate(t, dsn, definition("1")); !strings.Contains(out, "applied definition functions/answer.sql") {
		t.Fatalf("first up said %q", out)
	}
	sum := sha256.Sum256([]byte("CREATE OR REPLACE FUNCTION public.answer() RETURNS int LANGUAGE sql AS $$ SELECT 1 $$;"))
	if got := value[string](t, dsn, `SELECT checksum FROM public.schema_definitions WHERE name = 'functions/answer.sql'`); got != hex.EncodeToString(sum[:]) {
		t.Fatalf("recorded checksum %s, want the file's", got)
	}
	// Replaced behind the runner's back: an unchanged file must not be applied again.
	exec(t, dsn, `CREATE OR REPLACE FUNCTION public.answer() RETURNS int LANGUAGE sql AS $$ SELECT 2 $$`)
	if out := mustMigrate(t, dsn, definition("1")); strings.Contains(out, "applied definition") ||
		value[int](t, dsn, answer) != 2 {
		t.Fatalf("an unchanged definition was applied again: %q", out)
	}
	if out := mustMigrate(t, dsn, definition("3")); !strings.Contains(out, "applied definition functions/answer.sql") ||
		value[int](t, dsn, answer) != 3 {
		t.Fatalf("a changed definition was not applied: %q", out)
	}
}

// The trigger's row, which a drop and a create would replace; xmin is the transaction that last wrote it.
const stampRow = `SELECT oid::text || ' ' || xmin::text FROM pg_trigger WHERE tgname = 'a_stamp'`

// CREATE OR REPLACE TRIGGER keeps the trigger it replaces: the same row, rewritten with its function's, in one
// transaction.
func TestAChangedFunctionFileReplacesItsTriggerInPlace(t *testing.T) {
	t.Parallel()
	dsn := testutil.NewEmptyPostgresDatabase(t)
	mustMigrate(t, dsn, withDefinitions)
	before := value[string](t, dsn, stampRow)
	changed := with(withDefinitions, "definitions/functions/stamp.sql",
		stampFunction+"\n"+strings.Replace(stampTrigger, "INSERT", "INSERT OR UPDATE", 1))
	mustMigrate(t, dsn, changed)
	if got := value[string](t, dsn, `SELECT pg_get_triggerdef(oid) FROM pg_trigger WHERE tgname = 'a_stamp'`); !strings.Contains(got, "INSERT OR UPDATE") {
		t.Fatalf("the trigger is %s, want the changed file's", got)
	}
	after := value[string](t, dsn, stampRow)
	if oid, _, _ := strings.Cut(before, " "); !strings.HasPrefix(after, oid+" ") {
		t.Fatalf("the trigger is row %s, was %s: it was dropped and made again", after, before)
	}
	if _, xmin, _ := strings.Cut(after, " "); value[string](t, dsn, `SELECT xmin::text FROM pg_proc WHERE proname = 'stamp'`) != xmin {
		t.Fatal("the trigger and its function were written in two transactions")
	}
}

func TestADefinitionAMigrationDroppedIsAppliedAgain(t *testing.T) {
	t.Parallel()
	dsn := testutil.NewEmptyPostgresDatabase(t)
	mustMigrate(t, dsn, withDefinitions)
	recreated := with(withDefinitions, "3_a_again.up.sql",
		"DROP VIEW public.a_ids; DROP TABLE public.a; CREATE TABLE public.a (id int);")
	out := mustMigrate(t, dsn, recreated)
	if !strings.Contains(out, "applied definition functions/stamp.sql") ||
		!strings.Contains(out, "applied definition views/a_ids.sql") {
		t.Fatalf("up after a migration recreated the table said %q, want its trigger's file and view applied again", out)
	}
	exec(t, dsn, `INSERT INTO public.a (id) VALUES (1)`)
	if got := value[int](t, dsn, `SELECT id FROM public.a_ids`); got != 7 {
		t.Fatalf("the recreated table's row reads %d through the view, want the trigger's 7", got)
	}
	if out := mustMigrate(t, dsn, recreated); !strings.Contains(out, "no change") {
		t.Fatalf("an up with every trigger in place said %q, want nothing applied", out)
	}
}

func TestADefinitionNoLongerShippedIsDropped(t *testing.T) {
	t.Parallel()
	dsn := testutil.NewEmptyPostgresDatabase(t)
	mustMigrate(t, dsn, withDefinitions)
	// The trigger goes with its function, or the function's drop is refused.
	out := mustMigrate(t, dsn, twoTables)
	for _, path := range []string{"views/a_ids.sql", "functions/stamp.sql"} {
		if !strings.Contains(out, "dropped definition "+path) {
			t.Errorf("up without %s said %q", path, out)
		}
	}
	if got := value[int](t, dsn, `SELECT count(*) FROM public.schema_definitions`); got != 0 {
		t.Fatalf("%d definitions still recorded", got)
	}
	if value[int](t, dsn, `SELECT count(*) FROM pg_proc WHERE proname = 'stamp'`)+
		value[int](t, dsn, `SELECT count(*) FROM pg_trigger WHERE tgname = 'a_stamp'`) != 0 ||
		value[bool](t, dsn, `SELECT to_regclass('public.a_ids') IS NOT NULL`) {
		t.Fatal("a definition no longer shipped is still in the database")
	}
}

// A function's file is the home of every trigger that runs it: one it no longer makes goes when the file is applied.
func TestATriggerItsFunctionsFileNoLongerMakesIsDropped(t *testing.T) {
	t.Parallel()
	dsn := testutil.NewEmptyPostgresDatabase(t)
	mustMigrate(t, dsn, withDefinitions)
	mustMigrate(t, dsn, with(withDefinitions, "definitions/functions/stamp.sql", stampFunction))
	if got := value[int](t, dsn, `SELECT count(*) FROM pg_trigger WHERE tgname = 'a_stamp'`); got != 0 {
		t.Fatal("a trigger its function's file no longer makes still runs")
	}
}

// Moved from one function's file to another's, a trigger is replaced in place whichever file is applied first.
func TestATriggerMovedToAnotherFunctionsFileIsNeverMissing(t *testing.T) {
	t.Parallel()
	dsn := testutil.NewEmptyPostgresDatabase(t)
	mustMigrate(t, dsn, withDefinitions)
	before := value[string](t, dsn, stampRow)
	// a_mark comes before stamp in path order, z_mark after it.
	for _, function := range []string{"a_mark", "z_mark"} {
		moved := with(withDefinitions, "definitions/functions/stamp.sql", stampFunction+"\n",
			"definitions/functions/"+function+".sql",
			strings.ReplaceAll(stampFunction+"\n"+stampTrigger, "public.stamp()", "public."+function+"()"))
		watch := watchTriggers(t, dsn)
		if err := migrateTo(t, dsn, moved, watch); err != nil {
			t.Fatalf("move to %s: %v\n%s", function, err, watch.out.String())
		}
		watch.check(t)
		if got := value[string](t, dsn, `SELECT tgfoid::regproc::text FROM pg_trigger WHERE tgname = 'a_stamp'`); got != function {
			t.Fatalf("a_stamp runs %s, want %s", got, function)
		}
		if oid, _, _ := strings.Cut(before, " "); !strings.HasPrefix(value[string](t, dsn, stampRow), oid+" ") {
			t.Fatalf("a_stamp moved to %s's file was dropped and made again", function)
		}
		mustMigrate(t, dsn, withDefinitions)
	}
}

// Runs a query each time the runner reports a step, between its transactions, as a running api would.
type callWatch struct {
	conn    *pgx.Conn
	query   string
	steps   int
	refused []string
}

func (w *callWatch) Write(line []byte) (int, error) {
	w.steps++
	if _, err := w.conn.Exec(context.Background(), w.query); err != nil {
		w.refused = append(w.refused, fmt.Sprintf("%v at %q", err, line))
	}
	return len(line), nil
}

// The api runs during an upgrade: a changed function that calls a new one goes live after it, and a new guard after
// the changed function it calls, whatever their names.
func TestAFunctionGoesLiveAfterTheOneItCalls(t *testing.T) {
	t.Parallel()
	answer := func(name, body string) string {
		return "CREATE OR REPLACE FUNCTION public." + name + " LANGUAGE plpgsql AS\n$$ BEGIN RETURN " + body + "; END $$;"
	}
	before := with(twoTables, "definitions/functions/a_changed.sql", answer("a_changed() RETURNS int", "1"),
		"definitions/functions/b_changed.sql", answer("b_changed() RETURNS int", "1"))
	guard := strings.ReplaceAll(strings.Replace(stampFunction, "7", "public.b_changed(7)", 1)+"\n"+stampTrigger, "stamp", "c_guard")
	for name, tc := range map[string]struct {
		query   string
		changes []string
	}{
		"a new helper": {"SELECT public.a_changed()", []string{
			"definitions/functions/a_changed.sql", answer("a_changed() RETURNS int", "public.z_helper()"),
			"definitions/functions/z_helper.sql", answer("z_helper() RETURNS int", "2")}},
		"a new guard": {"INSERT INTO public.a VALUES (1)", []string{
			"definitions/functions/b_changed.sql", answer("b_changed() RETURNS int", "1") + "\n" + answer("b_changed(n int) RETURNS int", "n"),
			"definitions/functions/c_guard.sql", guard}},
	} {
		t.Run(name, func(t *testing.T) {
			dsn := testutil.NewEmptyPostgresDatabase(t)
			mustMigrate(t, dsn, before)
			conn, err := pgx.Connect(context.Background(), dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close(context.Background())
			watch := &callWatch{conn: conn, query: tc.query}
			if err := migrateTo(t, dsn, with(before, tc.changes...), watch); err != nil {
				t.Fatal(err)
			}
			if watch.steps != 2 || len(watch.refused) > 0 {
				t.Fatalf("%s was refused %q in %d steps, want never in 2", tc.query, watch.refused, watch.steps)
			}
		})
	}
}

// Its file names it, or the runner could not tell a missing trigger, nor which file to apply again for it.
func TestATriggerMustRunTheFunctionWhoseFileMakesIt(t *testing.T) {
	t.Parallel()
	dsn := testutil.NewEmptyPostgresDatabase(t)
	// After stamp in path order, so the trigger's function exists when its file runs.
	misfiled := with(withDefinitions, "definitions/functions/z_other.sql",
		strings.ReplaceAll(stampFunction, "stamp()", "z_other()")+"\n"+strings.Replace(stampTrigger, "a_stamp", "a_other", 1))
	if _, err := migrateOn(t, dsn, misfiled); err == nil ||
		!strings.Contains(err.Error(), "makes trigger a_other on public.a, which does not run public.z_other") {
		t.Fatalf("up = %v, want the trigger in another function's file refused", err)
	}
	if got := value[int](t, dsn, `SELECT count(*) FROM pg_trigger WHERE tgname = 'a_other'`); got != 0 {
		t.Fatal("the refused file left its trigger")
	}
}

// A trigger its file makes in a form the runner does not read would look like one the file no longer makes, and go;
// the runner refuses the file instead.
func TestATriggerTheRunnerCannotReadIsRefusedNotDropped(t *testing.T) {
	t.Parallel()
	dsn := testutil.NewEmptyPostgresDatabase(t)
	unread := with(withDefinitions, "definitions/functions/stamp.sql",
		stampFunction+"\n"+strings.Replace(stampTrigger, "ON public.a", "ON a", 1))
	if _, err := migrateOn(t, dsn, unread); err == nil ||
		!strings.Contains(err.Error(), "makes trigger a_stamp on public.a in a form fiatless migrate does not read") {
		t.Fatalf("up = %v, want the trigger it cannot read refused", err)
	}
	mustMigrate(t, dsn, withDefinitions)
	if _, err := migrateOn(t, dsn, unread); err == nil {
		t.Fatal("an upgrade to a file whose trigger the runner cannot read was applied")
	}
	if got := value[int](t, dsn, `SELECT count(*) FROM pg_trigger WHERE tgname = 'a_stamp'`); got != 1 {
		t.Fatalf("%d triggers named a_stamp after the refused upgrade, want the one in place", got)
	}
}

// A function's file takes its triggers' tables one after another, so a writer that took them in another order can
// deadlock it; PostgreSQL rolls the file back whole, and the runner runs it again.
func TestAFunctionsFileThatDeadlocksWithAWriterRunsAgain(t *testing.T) {
	t.Parallel()
	// A server of its own: deadlock_timeout, which picks the session PostgreSQL rolls back, is a superuser's setting.
	dsn := testutil.StartPostgresRelease(t, testutil.PostgresImage)
	both := stampFunction + "\n" + stampTrigger + "\n" + strings.NewReplacer("a_stamp", "b_stamp", "public.a", "public.b").
		Replace(stampTrigger)
	mustMigrate(t, dsn, with(withDefinitions, "definitions/functions/stamp.sql", both))
	// The runner's session finds the deadlock, after 2 s; the writer's would only after a minute.
	exec(t, dsn, `ALTER ROLE CURRENT_USER SET deadlock_timeout = '2s'`)
	ctx := context.Background()
	writer, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close(ctx)
	if _, err := writer.Exec(ctx, `SET deadlock_timeout = '1min'`); err != nil {
		t.Fatal(err)
	}
	tx, err := writer.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `INSERT INTO public.b (id) VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	type result struct {
		out string
		err error
	}
	done := make(chan result, 1)
	changed := with(withDefinitions, "definitions/functions/stamp.sql", strings.Replace(both, ":= 7", ":= 8", 1))
	go func() {
		out, err := migrateOn(t, dsn, changed)
		done <- result{out, err}
	}()
	// The runner holds a's lock and waits for b's, which the writer holds.
	for waited := 0; value[int](t, dsn, `SELECT count(*) FROM pg_locks WHERE NOT granted
		AND relation = 'public.b'::regclass`) == 0; waited++ {
		if waited == 1000 {
			t.Fatal("the runner never waited for public.b")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO public.a (id) VALUES (1)`); err != nil {
		t.Fatalf("the writer: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	got := <-done
	if got.err != nil || !strings.Contains(got.out, "definition functions/stamp.sql deadlocked with another session") ||
		!strings.Contains(got.out, "applied definition functions/stamp.sql") {
		t.Fatalf("the runner: %v\n%s", got.err, got.out)
	}
	exec(t, dsn, `INSERT INTO public.b (id) VALUES (2)`)
	if got := value[int](t, dsn, `SELECT max(id) FROM public.b`); got != 8 {
		t.Fatalf("a row of b reads %d after the runner, want the changed file's 8", got)
	}
}

// Reads pg_trigger each time the runner reports a step, which it does between its transactions.
type triggerWatch struct {
	conn  *pgx.Conn
	out   bytes.Buffer
	short []string
}

func watchTriggers(t *testing.T, dsn string) *triggerWatch {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return &triggerWatch{conn: conn}
}

func (w *triggerWatch) Write(line []byte) (int, error) {
	var count int
	if err := w.conn.QueryRow(context.Background(), `SELECT count(*) FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid
		WHERE c.relnamespace = 'public'::regnamespace AND NOT t.tgisinternal`).Scan(&count); err != nil {
		return 0, err
	}
	if count == 0 {
		w.short = append(w.short, fmt.Sprintf("no trigger at %q", line))
	}
	return w.out.Write(line)
}

func (w *triggerWatch) check(t *testing.T) {
	t.Helper()
	if w.out.Len() == 0 || len(w.short) > 0 {
		t.Fatalf("want a trigger at every step: %v\n%s", w.short, w.out.String())
	}
}

// Its path is how a later release drops it.
func TestADefinitionMustMakeWhatItsPathNames(t *testing.T) {
	t.Parallel()
	dsn := testutil.NewEmptyPostgresDatabase(t)
	misnamed := with(twoTables, "definitions/functions/answer.sql",
		"CREATE OR REPLACE FUNCTION public.other() RETURNS int LANGUAGE sql AS $$ SELECT 1 $$;")
	if _, err := migrateOn(t, dsn, misnamed); err == nil || !strings.Contains(err.Error(), "left 0 functions named answer") {
		t.Fatalf("up = %v, want the misnamed definition refused", err)
	}
	if value[int](t, dsn, `SELECT count(*) FROM pg_proc WHERE proname = 'other'`) != 0 ||
		value[int](t, dsn, `SELECT count(*) FROM public.schema_definitions`) != 0 {
		t.Fatal("the refused definition left part of itself")
	}
}

// customer_payments reads deposit_wallet_accepted_assets, which comes after it in path order.
func TestAViewThatReadsALaterViewWaitsForIt(t *testing.T) {
	t.Parallel()
	dsn := testutil.NewEmptyPostgresDatabase(t)
	reading := with(twoTables,
		"definitions/views/a_first.sql", `CREATE OR REPLACE VIEW public.a_first AS SELECT id FROM public.b_second;`,
		"definitions/views/b_second.sql", `CREATE OR REPLACE VIEW public.b_second AS SELECT id FROM public.b;`,
		"definitions/views/c_third.sql", `CREATE OR REPLACE VIEW public.c_third AS SELECT id FROM public.a_first;`)
	out := mustMigrate(t, dsn, reading)
	first, second := strings.Index(out, "applied definition views/a_first.sql"), strings.Index(out, "applied definition views/b_second.sql")
	if first < 0 || second < 0 || second > first {
		t.Fatalf("up said %q, want b_second applied, then a_first", out)
	}
	// In path order a_first would go while c_third reads it, in reverse b_second while a_first does: each view goes after
	// the views that read it, so the server refuses no drop.
	out, met := upTraced(t, dsn, twoTables)
	if len(met) != 0 || !strings.Contains(out, "dropped definition views/a_first.sql") ||
		!strings.Contains(out, "dropped definition views/b_second.sql") || !strings.Contains(out, "dropped definition views/c_third.sql") ||
		value[int](t, dsn, `SELECT count(*) FROM pg_class WHERE relkind = 'v' AND relnamespace = 'public'::regnamespace`) != 0 {
		t.Fatalf("up without the three views met %v and said %q", met, out)
	}
	lost := with(twoTables, "definitions/views/a_lost.sql", `CREATE OR REPLACE VIEW public.a_lost AS SELECT id FROM public.nowhere;`)
	if _, err := migrateOn(t, dsn, lost); err == nil || !strings.Contains(err.Error(), "definitions/views/a_lost.sql") ||
		!strings.Contains(err.Error(), "nowhere") {
		t.Fatalf("a view that reads nothing shipped = %v, want its file and the missing relation named", err)
	}
}

// The previous release's image, rolled back to on the same version, takes back a column the newer view gained; the view
// that reads it stays, and both end as a fresh install makes them.
func TestAViewThatLosesAColumnIsMadeAgainWithItsReaders(t *testing.T) {
	t.Parallel()
	older := with(twoTables,
		"definitions/views/b_ids.sql", `CREATE OR REPLACE VIEW public.b_ids AS SELECT id FROM public.b;
GRANT SELECT ON public.b_ids TO fiatless_admin;`,
		"definitions/views/c_reads.sql", `CREATE OR REPLACE VIEW public.c_reads AS SELECT id FROM public.b_ids;
GRANT SELECT ON public.c_reads TO fiatless_runtime;`)
	newer := with(older, "definitions/views/b_ids.sql", `CREATE OR REPLACE VIEW public.b_ids AS SELECT id, id + 1 AS next FROM public.b;`)
	const state = `SELECT string_agg(relname || ' ' || pg_get_viewdef(oid) || ' ' || coalesce(relacl::text, ''), '; ' ORDER BY relname)
		FROM pg_class WHERE relkind = 'v' AND relnamespace = 'public'::regnamespace`
	fresh, back := testutil.NewEmptyPostgresDatabase(t), testutil.NewEmptyPostgresDatabase(t)
	mustMigrate(t, fresh, older)
	mustMigrate(t, back, newer)
	mustMigrate(t, back, older)
	if want, got := value[string](t, fresh, state), value[string](t, back, state); got != want {
		t.Fatalf("rolled back to, the views are %q, a fresh install's %q", got, want)
	}
	if out := mustMigrate(t, back, older); !strings.Contains(out, "no change") {
		t.Fatalf("a second run said %q, want nothing left to apply", out)
	}
}

// The errors the server answered a run with. PostgreSQL logs each as an ERROR, and on the one image its log is the
// container's, where the quick start sends a new operator for the first password.
type serverErrors []string

func (s *serverErrors) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}

func (s *serverErrors) TraceQueryEnd(_ context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	if refused, ok := errors.AsType[*pgconn.PgError](data.Err); ok {
		*s = append(*s, refused.Code+" "+refused.Message)
	}
}

// up on a new empty database, and the errors the server answered it with.
func upOnEmpty(t *testing.T, fsys fs.FS) serverErrors {
	t.Helper()
	_, met := upTraced(t, testutil.NewEmptyPostgresDatabase(t), fsys)
	return met
}

// up, what it said, and the errors the server answered it with.
func upTraced(t *testing.T, dsn string, fsys fs.FS) (string, serverErrors) {
	t.Helper()
	config, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	var met serverErrors
	config.Tracer = &met
	conn, err := pgx.ConnectConfig(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	var out bytes.Buffer
	if err := migrate.Up(context.Background(), conn, fsys, &out); err != nil {
		t.Fatalf("up: %v\n%s", err, out.String())
	}
	return out.String(), met
}

// A view is applied after each view it names as public.<view>, so a fresh install meets no server error: the shipped
// customer_payments reads deposit_wallet_accepted_assets, later in path order. A read the order cannot see still
// applies, on the retry.
func TestAFreshInstallAppliesEachViewAfterTheViewsItReads(t *testing.T) {
	t.Parallel()
	reading := with(twoTables,
		"definitions/views/a_first.sql", `CREATE OR REPLACE VIEW public.a_first AS SELECT id FROM public.b_second;`,
		"definitions/views/b_second.sql", `CREATE OR REPLACE VIEW public.b_second AS SELECT id FROM public.b;`)
	set, err := migrate.Load(reading)
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, definition := range set.Definitions {
		paths = append(paths, definition.Path)
	}
	if !slices.Equal(paths, []string{"views/b_second.sql", "views/a_first.sql"}) {
		t.Errorf("loaded %v, want views/b_second.sql first, which views/a_first.sql reads", paths)
	}
	for name, fsys := range map[string]fs.FS{"a view read by an earlier one": reading, "the shipped schema": schemahead.Migrations} {
		if met := upOnEmpty(t, fsys); len(met) != 0 {
			t.Errorf("%s: a fresh install met %v", name, met)
		}
	}
	unseen := with(reading,
		"definitions/views/a_first.sql", `CREATE OR REPLACE VIEW public.a_first AS SELECT id FROM b_second;`)
	if met := upOnEmpty(t, unseen); len(met) != 1 || !strings.HasPrefix(met[0], "42P01 ") {
		t.Fatalf("a read the order cannot see met %v, want one undefined_table before the retry", met)
	}
}

func TestTwoRunsAtOnceApplyEachMigrationOnce(t *testing.T) {
	t.Parallel()
	dsn := testutil.NewEmptyPostgresDatabase(t)
	// Long enough that the second run starts while the first holds the lock.
	slow := with(withDefinitions, "1_a.up.sql", "CREATE TABLE public.a (id int); SELECT pg_sleep(1);")
	outputs := make([]string, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	for i := range 2 {
		go func() {
			defer wg.Done()
			outputs[i], errs[i] = migrateOn(t, dsn, slow)
		}()
	}
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("two runs at once: %v / %v\n%s\n%s", errs[0], errs[1], outputs[0], outputs[1])
	}
	both := outputs[0] + outputs[1]
	if strings.Count(both, "applied 1_a") != 1 || strings.Count(both, "applied definition views/a_ids.sql") != 1 ||
		!strings.Contains(both, "waiting for another migration") {
		t.Fatalf("two runs at once said\n%s\n%s", outputs[0], outputs[1])
	}
}

func TestTheRunnerAppliesTheShippedMigrationsToAnEmptyDatabase(t *testing.T) {
	t.Parallel()
	dsn := testutil.NewEmptyPostgresDatabase(t)
	mustMigrate(t, dsn, schemahead.Migrations)
	if got := value[int64](t, dsn, `SELECT version FROM public.schema_migrations WHERE NOT dirty`); uint64(got) != schemahead.Version {
		t.Fatalf("the shipped migrations left version %d, want %d", got, schemahead.Version)
	}
	set, err := migrate.Load(schemahead.Migrations)
	if err != nil {
		t.Fatal(err)
	}
	if got := value[int](t, dsn, `SELECT count(*) FROM public.schema_definitions`); got != len(set.Definitions) || got == 0 {
		t.Fatalf("schema_definitions records %d definitions, want the %d shipped", got, len(set.Definitions))
	}
	// A new install pays within the limits without an approver.
	if got := value[string](t, dsn, `SELECT mode FROM public.payout_approval_settings`); got != "auto" {
		t.Fatalf("a fresh install approves payouts in mode %q, want auto", got)
	}
	// The api reads it before it starts, as fiatless_runtime.
	if !value[bool](t, dsn, `SELECT has_table_privilege('fiatless_runtime', 'public.schema_definitions', 'SELECT')`) {
		t.Fatal("fiatless_runtime may not read schema_definitions, so the api cannot compare its definitions")
	}
	if drift := checked(t, dsn, set); drift.Refuses() || drift.String() != "" {
		t.Fatalf("a fresh install's definitions differ from the shipped ones: %s", drift)
	}
}

// A role that may create in public, as a provider's administrator may, leaves no table of its own behind: the schema
// owner could not read it.
func TestAFirstRunAsAnotherRoleLeavesNothing(t *testing.T) {
	t.Parallel()
	dsn := testutil.NewEmptyPostgresDatabase(t)
	exec(t, dsn, "GRANT CREATE ON SCHEMA public TO "+testutil.PostgresRuntimeRole)
	other := strings.Replace(dsn, testutil.PostgresSchemaOwner, testutil.PostgresRuntimeRole, 1)
	if out, err := migrateOn(t, other, schemahead.Migrations); err == nil ||
		!strings.Contains(err.Error(), "the schema must be built as fiatless_schema_owner, got fiatless_runtime") {
		t.Fatalf("up as another role = %v, want the refusal naming both roles\n%s", err, out)
	}
	if left := value[int](t, dsn, `SELECT count(*) FROM pg_class WHERE relnamespace = 'public'::regnamespace`); left != 0 {
		t.Fatalf("the refused run left %d relations", left)
	}
	exec(t, dsn, "REVOKE CREATE ON SCHEMA public FROM "+testutil.PostgresRuntimeRole)
	if _, err := migrateOn(t, other, schemahead.Migrations); err == nil || !strings.HasSuffix(err.Error(),
		"the schema must be built as fiatless_schema_owner, got fiatless_runtime: correct "+migrate.DatabaseSetting) {
		t.Fatalf("up as a role that may not create in public = %v, want both roles and the setting named", err)
	}
	mustMigrate(t, dsn, schemahead.Migrations)
}

func TestPathReadsAMigrationsDirectory(t *testing.T) {
	t.Parallel()
	dsn := testutil.NewEmptyPostgresDatabase(t)
	dir := t.TempDir()
	for name, file := range twoTables {
		if err := os.WriteFile(filepath.Join(dir, name), file.Data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The embedded set is the shipped one; -path must win over it.
	mustMigrate(t, dsn, schemahead.Migrations, "-path", dir)
	if got := value[string](t, dsn, versionRows); got != "2 false" {
		t.Fatalf("-path applied %q, want the directory's two migrations", got)
	}
}

// CREATE OR REPLACE keeps the comment and the grants a file no longer gives: the runner clears them first, so an
// upgraded database ends as a fresh install of the same files does.
func TestADefinitionKeepsOnlyTheCommentsAndGrantsItsFileGives(t *testing.T) {
	t.Parallel()
	first := with(twoTables,
		"definitions/functions/answer.sql", `CREATE OR REPLACE FUNCTION public.answer() RETURNS int LANGUAGE sql AS 'SELECT 1';
COMMENT ON FUNCTION public.answer() IS 'one';
REVOKE ALL ON FUNCTION public.answer() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.answer() TO fiatless_admin;`,
		"definitions/functions/stamp.sql", `CREATE OR REPLACE FUNCTION public.stamp() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NEW; END';
CREATE OR REPLACE TRIGGER a_stamp BEFORE UPDATE ON public.a FOR EACH ROW EXECUTE FUNCTION public.stamp();
COMMENT ON TRIGGER a_stamp ON public.a IS 'stamps';`,
		"definitions/views/a_ids.sql", `CREATE OR REPLACE VIEW public.a_ids AS SELECT id FROM public.a;
COMMENT ON VIEW public.a_ids IS 'ids';
COMMENT ON COLUMN public.a_ids.id IS 'an id';
GRANT SELECT ON public.a_ids TO fiatless_admin;`)
	second := with(twoTables,
		"definitions/functions/answer.sql", `CREATE OR REPLACE FUNCTION public.answer() RETURNS int LANGUAGE sql AS 'SELECT 2';
REVOKE ALL ON FUNCTION public.answer() FROM PUBLIC;`,
		"definitions/functions/stamp.sql", `CREATE OR REPLACE FUNCTION public.stamp() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN OLD; END';
CREATE OR REPLACE TRIGGER a_stamp BEFORE UPDATE ON public.a FOR EACH ROW EXECUTE FUNCTION public.stamp();`,
		"definitions/views/a_ids.sql", `CREATE OR REPLACE VIEW public.a_ids AS SELECT id FROM public.a WHERE id > 0;
GRANT SELECT ON public.a_ids TO fiatless_runtime;`)
	const state = `
		SELECT COALESCE(p.proacl::text, '') || '|' || COALESCE(obj_description(p.oid, 'pg_proc'), '') || '|' ||
		       COALESCE(c.relacl::text, '') || '|' || COALESCE(obj_description(c.oid, 'pg_class'), '') || '|' ||
		       COALESCE(col_description(c.oid, 1), '') || '|' ||
		       COALESCE((SELECT obj_description(t.oid, 'pg_trigger') FROM pg_trigger t WHERE t.tgname = 'a_stamp'), '')
		  FROM pg_proc p, pg_class c WHERE p.oid = 'public.answer()'::regprocedure AND c.oid = 'public.a_ids'::regclass`
	fresh, upgraded := testutil.NewEmptyPostgresDatabase(t), testutil.NewEmptyPostgresDatabase(t)
	mustMigrate(t, fresh, second)
	mustMigrate(t, upgraded, first)
	mustMigrate(t, upgraded, second)
	if want, got := value[string](t, fresh, state), value[string](t, upgraded, state); got != want {
		t.Fatalf("an upgraded database keeps %q, a fresh one %q", got, want)
	}
}
