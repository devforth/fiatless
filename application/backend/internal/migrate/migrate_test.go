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
		"1_a.up.sql", "CREATE TABLE a ();", "1_a.down.sql", "DROP TABLE a;",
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
	if !slices.Equal(steps, []string{"1_a", "2_b"}) || !set.Steps[0].HasDown || set.Steps[1].HasDown {
		t.Fatalf("steps = %v (downs %v %v), want 1_a with its down, then 2_b", steps, set.Steps[0].HasDown,
			set.Steps[1].HasDown)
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
		"a down with no up":      {files("7_a.down.sql", "--"), "has a down file and no up file"},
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
	for _, words := range [][]string{nil, {"up"}, {"version"}, {"down", "2"}, {"down", "-all"}, {"force", "-1"},
		{"force", "171"}} {
		if _, err := migrate.ParseCommand(words); err != nil {
			t.Errorf("%q: %v", words, err)
		}
	}
	for words, want := range map[string]string{"down": "unknown migrate command", "down 0": "down takes a count",
		"down all": "down takes a count", "force -2": "force takes a version", "force": "unknown migrate command",
		"goto 3": "unknown migrate command", "up 2": "unknown migrate command"} {
		if _, err := migrate.ParseCommand(strings.Fields(words)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want a refusal saying %q", words, err, want)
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
	"1_a.up.sql", "CREATE TABLE public.a (id int);", "1_a.down.sql", "DROP TABLE public.a;",
	"2_b.up.sql", "CREATE TABLE public.b (id int);", "2_b.down.sql", "DROP TABLE public.b;",
)

func TestUpAppliesEachMigrationOnceAndRecordsItAsGolangMigrateDoes(t *testing.T) {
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

func TestAFailedMigrationStaysDirtyAndEveryRunRefusesUntilForced(t *testing.T) {
	t.Parallel()
	dsn := testutil.NewEmptyPostgresDatabase(t)
	broken := with(twoTables, "2_b.up.sql", "CREATE TABLE public.b (id int);\nSELECT no_such_column FROM public.a;")
	_, err := migrateOn(t, dsn, broken)
	if err == nil || !strings.Contains(err.Error(), "2_b.up.sql, line 2") ||
		!strings.Contains(err.Error(), "version 2 stays dirty") {
		t.Fatalf("up = %v, want the file, its line and the dirty version named", err)
	}
	if got := value[string](t, dsn, versionRows); got != "2 true" {
		t.Fatalf("schema_migrations = %q, want 2 true", got)
	}
	// One simple query is one transaction: the table the file created first is gone with it.
	if value[bool](t, dsn, `SELECT to_regclass('public.b') IS NOT NULL`) {
		t.Fatal("the failed migration left part of itself applied")
	}
	if _, err := migrateOn(t, dsn, twoTables); err == nil || !strings.Contains(err.Error(), "dirty") {
		t.Fatalf("up on a dirty version = %v, want a refusal", err)
	}
	if _, err := migrateOn(t, dsn, twoTables, "down", "1"); err == nil || !strings.Contains(err.Error(), "dirty") {
		t.Fatalf("down on a dirty version = %v, want a refusal", err)
	}
	mustMigrate(t, dsn, twoTables, "force", "1")
	if got := mustMigrate(t, dsn, twoTables, "version"); got != "1\n" {
		t.Fatalf("version after force printed %q", got)
	}
	mustMigrate(t, dsn, twoTables)
	if got := value[string](t, dsn, versionRows); got != "2 false" {
		t.Fatalf("schema_migrations = %q after the repaired up, want 2 false", got)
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
	older := files("1_a.up.sql", "CREATE TABLE public.a (id int);", "1_a.down.sql", "DROP TABLE public.a;")
	if out := mustMigrate(t, dsn, older); !strings.Contains(out, "newer than this binary's 1: nothing applied") {
		t.Fatalf("an older binary's up said %q", out)
	}
	if got := value[int](t, dsn, `SELECT count(*) FROM public.schema_definitions`); got != 2 {
		t.Fatalf("the older binary left %d of the newer release's 2 definitions recorded", got)
	}
	if !value[bool](t, dsn, `SELECT to_regclass('public.a_ids') IS NOT NULL`) {
		t.Fatal("the older binary dropped a definition of the newer release")
	}
	if _, err := migrateOn(t, dsn, older, "down", "1"); err == nil || !strings.Contains(err.Error(), "does not ship") {
		t.Fatalf("an older binary's down = %v, want a refusal of the migration it does not ship", err)
	}
}

func TestAVersionThisBinaryDoesNotShipIsRefused(t *testing.T) {
	t.Parallel()
	dsn := testutil.NewEmptyPostgresDatabase(t)
	gap := files("1_a.up.sql", "CREATE TABLE public.a (id int);", "3_c.up.sql", "CREATE TABLE public.c (id int);")
	mustMigrate(t, dsn, gap, "force", "2")
	if _, err := migrateOn(t, dsn, gap); err == nil || !strings.Contains(err.Error(), "version 2, which this binary does not ship") {
		t.Fatalf("up from an unshipped version = %v", err)
	}
}

func TestDownRollsBackToEachEarlierVersionAndToNothing(t *testing.T) {
	t.Parallel()
	dsn := testutil.NewEmptyPostgresDatabase(t)
	mustMigrate(t, dsn, twoTables)
	if _, err := migrateOn(t, dsn, twoTables, "down", "3"); err == nil ||
		!strings.Contains(err.Error(), "asks for more than the 2 migrations applied") {
		t.Fatalf("down 3 with two migrations applied = %v", err)
	}
	noDown := with(twoTables)
	delete(noDown, "2_b.down.sql")
	if _, err := migrateOn(t, dsn, noDown, "down", "1"); err == nil || !strings.Contains(err.Error(), "no down file") {
		t.Fatalf("down without a down file = %v", err)
	}
	mustMigrate(t, dsn, twoTables, "down", "1")
	if got := value[string](t, dsn, versionRows); got != "1 false" ||
		value[bool](t, dsn, `SELECT to_regclass('public.b') IS NOT NULL`) {
		t.Fatalf("after down 1: schema_migrations = %q, or b is still there", got)
	}
	mustMigrate(t, dsn, twoTables, "down", "-all")
	if got := value[string](t, dsn, versionRows); got != "" ||
		value[bool](t, dsn, `SELECT to_regclass('public.a') IS NOT NULL`) {
		t.Fatalf("after down -all: schema_migrations = %q, or a is still there", got)
	}
	if out := mustMigrate(t, dsn, twoTables, "down", "-all"); !strings.Contains(out, "nothing to roll back") {
		t.Fatalf("a second down -all said %q", out)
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
		watch := watchTriggers(t, dsn, 1)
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

// Before triggers moved into their functions' files each had its own, recorded as triggers/<name>.sql. An upgrade
// forgets that record and drops nothing: each step leaves the trigger in place and it stays the same row.
func TestATriggerFileOfTheEarlierLayoutMovesWithoutADrop(t *testing.T) {
	t.Parallel()
	dsn := testutil.NewEmptyPostgresDatabase(t)
	// As the earlier release left it: the function's file without the trigger, and the trigger's file recorded.
	mustMigrate(t, dsn, with(withDefinitions, "definitions/functions/stamp.sql", stampFunction))
	exec(t, dsn, strings.Replace(stampTrigger, "CREATE OR REPLACE", "CREATE", 1))
	exec(t, dsn, `INSERT INTO public.schema_definitions (name, checksum) VALUES ('triggers/a_stamp.sql', 'earlier')`)
	before := value[string](t, dsn, stampRow)
	watch := watchTriggers(t, dsn, 1)
	if err := migrateTo(t, dsn, withDefinitions, watch); err != nil {
		t.Fatalf("up: %v\n%s", err, watch.out.String())
	}
	watch.check(t)
	if out := watch.out.String(); !strings.Contains(out, "applied definition functions/stamp.sql") ||
		!strings.Contains(out, "moved definition triggers/a_stamp.sql to functions/stamp.sql") ||
		strings.Contains(out, "dropped") {
		t.Fatalf("the upgrade said %q", out)
	}
	if oid, _, _ := strings.Cut(before, " "); !strings.HasPrefix(value[string](t, dsn, stampRow), oid+" ") {
		t.Fatal("the moved trigger was dropped and made again")
	}
	if got := value[string](t, dsn, `SELECT string_agg(name, ',' ORDER BY name) FROM public.schema_definitions`); got != "functions/stamp.sql,views/a_ids.sql" {
		t.Fatalf("schema_definitions records %s, want the shipped files alone", got)
	}
	// A trigger file whose trigger no shipped file makes is a trigger that went: dropped, as before.
	exec(t, dsn, `CREATE TRIGGER b_gone BEFORE INSERT ON public.b FOR EACH ROW EXECUTE FUNCTION public.stamp()`)
	exec(t, dsn, `INSERT INTO public.schema_definitions (name, checksum) VALUES ('triggers/b_gone.sql', 'earlier')`)
	if out := mustMigrate(t, dsn, withDefinitions); !strings.Contains(out, "dropped definition triggers/b_gone.sql") ||
		value[int](t, dsn, `SELECT count(*) FROM pg_trigger WHERE tgname = 'b_gone'`) != 0 {
		t.Fatalf("a trigger file no shipped file took over: %q", out)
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
	want  int
	out   bytes.Buffer
	short []string
}

func watchTriggers(t *testing.T, dsn string, want int) *triggerWatch {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return &triggerWatch{conn: conn, want: want}
}

func (w *triggerWatch) Write(line []byte) (int, error) {
	var count int
	if err := w.conn.QueryRow(context.Background(), `SELECT count(*) FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid
		WHERE c.relnamespace = 'public'::regnamespace AND NOT t.tgisinternal`).Scan(&count); err != nil {
		return 0, err
	}
	if count < w.want {
		w.short = append(w.short, fmt.Sprintf("%d triggers at %q", count, line))
	}
	return w.out.Write(line)
}

func (w *triggerWatch) check(t *testing.T) {
	t.Helper()
	if w.out.Len() == 0 || len(w.short) > 0 {
		t.Fatalf("want %d triggers at every step: %v\n%s", w.want, w.short, w.out.String())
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

// Back to nothing, the definitions a down leaves go after the downs: one that refuses, as the baseline's evidence
// guard does, leaves every rule in place.
func TestDownToNothingDropsTheDefinitionsAfterTheDowns(t *testing.T) {
	t.Parallel()
	dsn := testutil.NewEmptyPostgresDatabase(t)
	refusing := with(withDefinitions, "1_a.down.sql",
		"DO $$ BEGIN RAISE EXCEPTION 'public.a still holds rows' USING ERRCODE = '55000'; END $$;")
	delete(refusing, "2_b.up.sql")
	delete(refusing, "2_b.down.sql")
	mustMigrate(t, dsn, refusing)
	if _, err := migrateOn(t, dsn, refusing, "down", "-all"); err == nil || !strings.Contains(err.Error(), "still holds rows") {
		t.Fatalf("down -all past a refusing down = %v", err)
	}
	if got := value[int](t, dsn, `SELECT count(*) FROM public.schema_definitions`); got != 2 ||
		!value[bool](t, dsn, `SELECT to_regclass('public.a_ids') IS NOT NULL`) ||
		value[int](t, dsn, `SELECT count(*) FROM pg_trigger WHERE tgname = 'a_stamp'`) != 1 {
		t.Fatalf("a refused down left %d of the 2 definitions recorded, or dropped one of them", got)
	}
	mustMigrate(t, dsn, refusing, "force", "1")
	// A down drops what reads its tables, as the baseline's DROP TABLE ... CASCADE does; the functions go after it.
	cascading := with(refusing, "1_a.down.sql", "DROP TABLE public.a CASCADE;")
	mustMigrate(t, dsn, cascading, "down", "-all")
	if got := value[int](t, dsn, `SELECT count(*) FROM pg_class WHERE relnamespace = 'public'::regnamespace
		AND relname NOT IN ('schema_migrations', 'schema_migrations_pkey', 'schema_definitions', 'schema_definitions_pkey')`) +
		value[int](t, dsn, `SELECT count(*) FROM pg_proc WHERE pronamespace = 'public'::regnamespace`) +
		value[int](t, dsn, `SELECT count(*) FROM public.schema_definitions`); got != 0 {
		t.Fatalf("down -all left %d relations, functions and recorded definitions", got)
	}
	mustMigrate(t, dsn, cascading)
	if !value[bool](t, dsn, `SELECT to_regclass('public.a_ids') IS NOT NULL`) {
		t.Fatal("up after down -all did not apply the definitions again")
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
	// The api reads it before it starts, as fiatless_runtime.
	if !value[bool](t, dsn, `SELECT has_table_privilege('fiatless_runtime', 'public.schema_definitions', 'SELECT')`) {
		t.Fatal("fiatless_runtime may not read schema_definitions, so the api cannot compare its definitions")
	}
	if drift := checked(t, dsn, set); drift.Refuses() || drift.String() != "" {
		t.Fatalf("a fresh install's definitions differ from the shipped ones: %s", drift)
	}
	// The baseline's evidence guard passes the seeded role, the shipped settings and the runner's own records.
	mustMigrate(t, dsn, schemahead.Migrations, "down", "-all")
	if got := value[int](t, dsn, `SELECT count(*) FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relkind IN
		('r', 'v') AND relname NOT IN ('schema_migrations', 'schema_definitions')`) +
		value[int](t, dsn, `SELECT count(*) FROM pg_proc WHERE pronamespace = 'public'::regnamespace`); got != 0 {
		t.Fatalf("down -all left %d tables, views and functions", got)
	}
	mustMigrate(t, dsn, schemahead.Migrations)
	if got := value[int](t, dsn, `SELECT count(*) FROM public.schema_definitions`); got != len(set.Definitions) {
		t.Fatalf("up after down -all recorded %d definitions, want the %d shipped", got, len(set.Definitions))
	}
}

// The shipped schema as the release before the move left it: each trigger recorded as its own triggers/<name>.sql,
// each function's file of another text. The upgrade replaces each trigger with its function in one transaction, the
// same row unless PostgreSQL cannot replace it (a constraint trigger), and no step leaves one missing.
func TestAnUpgradeFromAFilePerTriggerKeepsEveryTrigger(t *testing.T) {
	t.Parallel()
	dsn := testutil.NewEmptyPostgresDatabase(t)
	mustMigrate(t, dsn, schemahead.Migrations)
	set, err := migrate.Load(schemahead.Migrations)
	if err != nil {
		t.Fatal(err)
	}
	homes, triggers := 0, 0
	for _, definition := range set.Definitions {
		if len(definition.Triggers) > 0 {
			homes, triggers = homes+1, triggers+len(definition.Triggers)
		}
	}
	const each = ` FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid JOIN pg_proc p ON p.oid = t.tgfoid
		WHERE c.relnamespace = 'public'::regnamespace AND NOT t.tgisinternal`
	if got := value[int](t, dsn, `SELECT count(*)`+each); got != triggers || triggers < 200 {
		t.Fatalf("a fresh install holds %d triggers, the files make %d", got, triggers)
	}
	exec(t, dsn, `UPDATE public.schema_definitions SET checksum = 'earlier'
		WHERE name IN (SELECT 'functions/' || p.proname || '.sql'`+each+`)`)
	exec(t, dsn, `INSERT INTO public.schema_definitions (name, checksum) SELECT 'triggers/' || t.tgname || '.sql', 'earlier'`+each)
	const rows = `SELECT string_agg(c.relname || '.' || t.tgname || ' ' || t.oid, ',' ORDER BY c.relname, t.tgname)` + each +
		` AND t.tgconstraint = 0`
	before := value[string](t, dsn, rows)

	watch := watchTriggers(t, dsn, triggers)
	if err := migrateTo(t, dsn, schemahead.Migrations, watch); err != nil {
		t.Fatalf("up: %v\n%s", err, watch.out.String())
	}
	watch.check(t)
	out := watch.out.String()
	if strings.Count(out, "applied definition functions/") != homes ||
		strings.Count(out, "moved definition triggers/") != triggers || strings.Contains(out, "dropped") {
		t.Fatalf("the upgrade said\n%s\nwant %d function files applied and %d trigger files moved", out, homes, triggers)
	}
	if value[string](t, dsn, rows) != before {
		t.Fatal("a trigger PostgreSQL can replace was dropped and made again")
	}
	if got := value[int](t, dsn, `SELECT count(*)`+each+` AND t.xmin::text <> p.xmin::text`); got != 0 {
		t.Fatalf("%d triggers were written in another transaction than their function", got)
	}
	if drift := checked(t, dsn, set); drift.String() != "" {
		t.Fatalf("after the upgrade the definitions differ from the shipped ones: %s", drift)
	}
	if out := mustMigrate(t, dsn, schemahead.Migrations); !strings.Contains(out, "no change") {
		t.Fatalf("a second up said %q", out)
	}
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
		"definitions/views/a_ids.sql", `CREATE OR REPLACE VIEW public.a_ids AS SELECT id FROM public.a;
COMMENT ON VIEW public.a_ids IS 'ids';
COMMENT ON COLUMN public.a_ids.id IS 'an id';
GRANT SELECT ON public.a_ids TO fiatless_admin;`)
	second := with(twoTables,
		"definitions/functions/answer.sql", `CREATE OR REPLACE FUNCTION public.answer() RETURNS int LANGUAGE sql AS 'SELECT 2';
REVOKE ALL ON FUNCTION public.answer() FROM PUBLIC;`,
		"definitions/views/a_ids.sql", `CREATE OR REPLACE VIEW public.a_ids AS SELECT id FROM public.a WHERE id > 0;
GRANT SELECT ON public.a_ids TO fiatless_runtime;`)
	const state = `
		SELECT COALESCE(p.proacl::text, '') || '|' || COALESCE(obj_description(p.oid, 'pg_proc'), '') || '|' ||
		       COALESCE(c.relacl::text, '') || '|' || COALESCE(obj_description(c.oid, 'pg_class'), '') || '|' ||
		       COALESCE(col_description(c.oid, 1), '')
		  FROM pg_proc p, pg_class c WHERE p.oid = 'public.answer()'::regprocedure AND c.oid = 'public.a_ids'::regclass`
	fresh, upgraded := testutil.NewEmptyPostgresDatabase(t), testutil.NewEmptyPostgresDatabase(t)
	mustMigrate(t, fresh, second)
	mustMigrate(t, upgraded, first)
	mustMigrate(t, upgraded, second)
	if want, got := value[string](t, fresh, state), value[string](t, upgraded, state); got != want {
		t.Fatalf("an upgraded database keeps %q, a fresh one %q", got, want)
	}
}
