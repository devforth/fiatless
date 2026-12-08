package migrate_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5"

	schemahead "fiatless"
	"fiatless/internal/migrate"
	"fiatless/internal/testutil"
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

// fiatless migrate as the deploy job runs it, on a test database.
func migrateOn(t *testing.T, dsn string, fsys fs.FS, words ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := migrate.Main(context.Background(), fsys, &out, append([]string{"-database", dsn}, words...))
	return out.String(), err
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
		"definitions/triggers/a_stamp.sql", "-- t",
		"definitions/functions/stamp.sql", "-- f",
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
	want := []string{"functions/answer.sql", "functions/stamp.sql", "views/a_view.sql", "triggers/a_stamp.sql"}
	if !slices.Equal(paths, want) {
		t.Fatalf("definitions = %v, want %v", paths, want)
	}
	sum := sha256.Sum256([]byte("-- f2"))
	if set.Definitions[0].Checksum != hex.EncodeToString(sum[:]) || set.Definitions[0].Object != "answer" {
		t.Fatalf("functions/answer.sql loaded as %+v", set.Definitions[0])
	}
}

func TestLoadRefusesWhatItCouldNotApplyOrDrop(t *testing.T) {
	const layout = "want functions/, views/ or triggers/<name>.sql"
	for name, c := range map[string]struct {
		set  fstest.MapFS
		want string
	}{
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

// A parse error can quote the value it could not parse, the password with it.
func TestAMalformedDatabaseValueIsRefusedWithoutBeingEchoed(t *testing.T) {
	out, err := migrateOn(t, "postgres://owner:hunter2@db.invalid:port/fiatless", files("1_a.up.sql", "--"))
	if err == nil || strings.Contains(err.Error()+out, "hunter2") {
		t.Fatalf("err = %v, output %q: want a refusal that does not show the password", err, out)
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

var withDefinitions = with(twoTables,
	"definitions/functions/stamp.sql", `CREATE OR REPLACE FUNCTION public.stamp() RETURNS trigger LANGUAGE plpgsql AS
$$ BEGIN NEW.id := 7; RETURN NEW; END $$;`,
	"definitions/triggers/a_stamp.sql",
	`CREATE TRIGGER a_stamp BEFORE INSERT ON public.a FOR EACH ROW EXECUTE FUNCTION public.stamp();`,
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
	if got := value[int](t, dsn, `SELECT count(*) FROM public.schema_definitions`); got != 3 {
		t.Fatalf("the older binary left %d of the newer release's 3 definitions recorded", got)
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

func TestATriggerIsDroppedBeforeItsFileCreatesItAgain(t *testing.T) {
	t.Parallel()
	dsn := testutil.NewEmptyPostgresDatabase(t)
	mustMigrate(t, dsn, withDefinitions)
	changed := with(withDefinitions, "definitions/triggers/a_stamp.sql",
		`CREATE TRIGGER a_stamp BEFORE INSERT OR UPDATE ON public.a FOR EACH ROW EXECUTE FUNCTION public.stamp();`)
	mustMigrate(t, dsn, changed)
	if got := value[int](t, dsn, `SELECT count(*) FROM pg_trigger WHERE tgname = 'a_stamp'`); got != 1 {
		t.Fatalf("%d triggers named a_stamp, want the one the changed file made", got)
	}
	if got := value[string](t, dsn, `SELECT pg_get_triggerdef(oid) FROM pg_trigger WHERE tgname = 'a_stamp'`); !strings.Contains(got, "INSERT OR UPDATE") {
		t.Fatalf("the trigger is %s, want the changed file's", got)
	}
}

func TestADefinitionAMigrationDroppedIsAppliedAgain(t *testing.T) {
	t.Parallel()
	dsn := testutil.NewEmptyPostgresDatabase(t)
	mustMigrate(t, dsn, withDefinitions)
	recreated := with(withDefinitions, "3_a_again.up.sql",
		"DROP VIEW public.a_ids; DROP TABLE public.a; CREATE TABLE public.a (id int);")
	out := mustMigrate(t, dsn, recreated)
	if !strings.Contains(out, "applied definition triggers/a_stamp.sql") ||
		!strings.Contains(out, "applied definition views/a_ids.sql") ||
		strings.Contains(out, "functions/stamp.sql") {
		t.Fatalf("up after a migration recreated the table said %q, want its trigger and view applied again", out)
	}
	exec(t, dsn, `INSERT INTO public.a (id) VALUES (1)`)
	if got := value[int](t, dsn, `SELECT id FROM public.a_ids`); got != 7 {
		t.Fatalf("the recreated table's row reads %d through the view, want the trigger's 7", got)
	}
}

func TestADefinitionNoLongerShippedIsDropped(t *testing.T) {
	t.Parallel()
	dsn := testutil.NewEmptyPostgresDatabase(t)
	mustMigrate(t, dsn, withDefinitions)
	// The trigger goes before the function it calls, or the function's drop is refused.
	out := mustMigrate(t, dsn, twoTables)
	for _, path := range []string{"triggers/a_stamp.sql", "views/a_ids.sql", "functions/stamp.sql"} {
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
	if got := value[int](t, dsn, `SELECT count(*) FROM public.schema_definitions`); got != 3 ||
		!value[bool](t, dsn, `SELECT to_regclass('public.a_ids') IS NOT NULL`) ||
		value[int](t, dsn, `SELECT count(*) FROM pg_trigger WHERE tgname = 'a_stamp'`) != 1 {
		t.Fatalf("a refused down left %d of the 3 definitions recorded, or dropped one of them", got)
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
		"definitions/views/b_second.sql", `CREATE OR REPLACE VIEW public.b_second AS SELECT id FROM public.b;`)
	out := mustMigrate(t, dsn, reading)
	first, second := strings.Index(out, "applied definition views/a_first.sql"), strings.Index(out, "applied definition views/b_second.sql")
	if first < 0 || second < 0 || second > first {
		t.Fatalf("up said %q, want b_second applied, then a_first", out)
	}
	// Dropped in reverse path order b_second would go first, while a_first still reads it.
	out = mustMigrate(t, dsn, twoTables)
	if !strings.Contains(out, "dropped definition views/a_first.sql") || !strings.Contains(out, "dropped definition views/b_second.sql") ||
		value[int](t, dsn, `SELECT count(*) FROM pg_class WHERE relkind = 'v' AND relnamespace = 'public'::regnamespace`) != 0 {
		t.Fatalf("up without both views said %q", out)
	}
	lost := with(twoTables, "definitions/views/a_lost.sql", `CREATE OR REPLACE VIEW public.a_lost AS SELECT id FROM public.nowhere;`)
	if _, err := migrateOn(t, dsn, lost); err == nil || !strings.Contains(err.Error(), "definitions/views/a_lost.sql") ||
		!strings.Contains(err.Error(), "nowhere") {
		t.Fatalf("a view that reads nothing shipped = %v, want its file and the missing relation named", err)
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
		// A go statement, which TestEveryConcurrentPackageIsRaceTested sees and wg.Go is not.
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
