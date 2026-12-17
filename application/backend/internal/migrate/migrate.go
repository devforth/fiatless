// Package migrate applies the schema in two layers. The versioned migrations go as golang-migrate applies them: one
// row in schema_migrations, its dirty flag set while a migration runs, its advisory lock. Then the repeatable
// definitions: definitions/functions/<name>.sql holds every function of that name and every trigger that runs it,
// whatever table it is on, and views/<name>.sql the view. A definition is applied when its text changed or its object
// or one of its triggers is gone, functions first, each in its own transaction recorded in schema_definitions; a view
// that reads a view not made yet waits for it. A function or view loses the comments and grants an earlier file gave
// it, a function's file replaces its triggers in place and drops one that runs it and no file makes, and one no longer
// shipped is dropped, its triggers with it. A changed definition must still serve the previous release's binary, which
// runs beside it until the deploy ends.
package migrate

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// The versioned migrations of a directory, oldest first, and its definitions in the order they are applied.
type Set struct {
	Steps       []Step
	Definitions []Definition
}

type Step struct {
	Version  int64
	Name     string // the file name before .up.sql
	Up, Down string
	HasDown  bool
}

type Definition struct {
	Path     string // under definitions/, as schema_definitions records it
	Kind     string
	Object   string
	Body     string
	Checksum string
	Triggers []Trigger // the triggers a function's file makes, each running that function
}

type Trigger struct{ Name, Table string }

// golang-migrate's value for no version.
const nilVersion int64 = -1

// The order definitions are applied in, and dropped in the reverse of: views call functions.
var kinds = []string{"functions", "views"}

var (
	stepFile   = regexp.MustCompile(`^([0-9]+)_(.+)\.(up|down)\.sql$`)
	objectName = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)
	trigger    = regexp.MustCompile(`(?ms)^CREATE (?:OR REPLACE )?(?:CONSTRAINT )?TRIGGER ([a-z_][a-z0-9_]*)\s.*?` +
		`\bON public\.([a-z_][a-z0-9_]*)\s`)
	relation = regexp.MustCompile(`\bpublic\.([a-z_][a-z0-9_]*)`)
)

// Load reads a migrations directory: <version>_<name>.up.sql and .down.sql, and definitions/.
func Load(fsys fs.FS) (Set, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return Set{}, fmt.Errorf("read the migrations: %w", err)
	}
	var set Set
	byVersion := map[int64]*Step{}
	ups := map[int64]bool{}
	for _, entry := range entries {
		match := stepFile.FindStringSubmatch(entry.Name())
		if entry.IsDir() || match == nil {
			continue
		}
		version, err := strconv.ParseInt(match[1], 10, 64)
		if err != nil {
			return Set{}, fmt.Errorf("migration %s: %w", entry.Name(), err)
		}
		body, err := fs.ReadFile(fsys, entry.Name())
		if err != nil {
			return Set{}, err
		}
		name := match[1] + "_" + match[2]
		step := byVersion[version]
		if step == nil {
			step = &Step{Version: version, Name: name}
			byVersion[version] = step
		} else if step.Name != name {
			return Set{}, fmt.Errorf("migrations %s and %s share version %d", step.Name, name, version)
		}
		if match[3] == "up" {
			step.Up, ups[version] = string(body), true
		} else {
			step.Down, step.HasDown = string(body), true
		}
	}
	for version, step := range byVersion {
		if !ups[version] {
			return Set{}, fmt.Errorf("migration %s has a down file and no up file", step.Name)
		}
		set.Steps = append(set.Steps, *step)
	}
	slices.SortFunc(set.Steps, func(a, b Step) int { return cmp.Compare(a.Version, b.Version) })

	err = fs.WalkDir(fsys, "definitions", func(name string, entry fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && name == "definitions" {
			return fs.SkipAll
		}
		if err != nil || entry.IsDir() || path.Ext(name) != ".sql" {
			return err
		}
		relative := strings.TrimPrefix(name, "definitions/")
		kind, file, _ := strings.Cut(relative, "/")
		object := strings.TrimSuffix(file, ".sql")
		if !slices.Contains(kinds, kind) || !objectName.MatchString(object) {
			return fmt.Errorf("definition %s: want functions/ or views/<name>.sql, the name in lower case; a trigger "+
				"goes in the file of the function it runs", name)
		}
		body, err := fs.ReadFile(fsys, name)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(body)
		definition := Definition{Path: relative, Kind: kind, Object: object, Body: string(body),
			Checksum: hex.EncodeToString(sum[:])}
		for _, made := range trigger.FindAllStringSubmatch(definition.Body, -1) {
			definition.Triggers = append(definition.Triggers, Trigger{Name: made[1], Table: made[2]})
		}
		set.Definitions = append(set.Definitions, definition)
		return nil
	})
	if err != nil {
		return Set{}, err
	}
	slices.SortFunc(set.Definitions, applyOrder)
	set.Definitions = readsFirst(set.Definitions)
	return set, nil
}

func applyOrder(a, b Definition) int {
	if order := slices.Index(kinds, a.Kind) - slices.Index(kinds, b.Kind); order != 0 {
		return order
	}
	return strings.Compare(a.Path, b.Path)
}

// Each view after the shipped views it names as public.<view>, else in apply order: a fresh install then meets no
// undefined_table, which PostgreSQL logs as an ERROR. A read written another way waits on settle's retry.
func readsFirst(definitions []Definition) []Definition {
	views := map[string]Definition{}
	for _, definition := range definitions {
		if definition.Kind == "views" {
			views[definition.Object] = definition
		}
	}
	ordered := make([]Definition, 0, len(definitions))
	placed := map[string]bool{}
	var place func(Definition)
	place = func(definition Definition) {
		if placed[definition.Path] {
			return
		}
		placed[definition.Path] = true
		if definition.Kind == "views" {
			for _, read := range relation.FindAllStringSubmatch(definition.Body, -1) {
				if view, shipped := views[read[1]]; shipped {
					place(view)
				}
			}
		}
		ordered = append(ordered, definition)
	}
	for _, definition := range definitions {
		place(definition)
	}
	return ordered
}

func (s Set) head() int64 {
	if len(s.Steps) == 0 {
		return nilVersion
	}
	return s.Steps[len(s.Steps)-1].Version
}

func (s Set) index(version int64) int {
	return slices.IndexFunc(s.Steps, func(step Step) bool { return step.Version == version })
}

// golang-migrate's key: its URL path, slash included, so the two exclude each other on a DSN spelled /<database>.
func lockKey(database string) int64 {
	sum := crc32.ChecksumIEEE([]byte("public\x00schema_migrations\x00/" + database))
	return int64(sum * 1486364155)
}

type runner struct {
	conn *pgx.Conn
	out  io.Writer
}

func (r *runner) lock(ctx context.Context) (func(), error) {
	var database string
	if err := r.conn.QueryRow(ctx, `SELECT current_database()`).Scan(&database); err != nil {
		return nil, fmt.Errorf("read the database name: %w", err)
	}
	key := lockKey(database)
	var locked bool
	if err := r.conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, key).Scan(&locked); err != nil {
		return nil, fmt.Errorf("take the migration lock: %w", err)
	}
	if !locked {
		fmt.Fprintln(r.out, "waiting for another migration of this database to finish")
		if _, err := r.conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, key); err != nil {
			return nil, fmt.Errorf("wait for the migration lock: %w", err)
		}
	}
	return func() { _, _ = r.conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, key) }, nil
}

// golang-migrate's table, created as it creates it.
func (r *runner) ensureVersionTable(ctx context.Context) error {
	_, err := r.conn.Exec(ctx,
		`CREATE TABLE IF NOT EXISTS public.schema_migrations (version bigint not null primary key, dirty boolean not null)`)
	return err
}

func (r *runner) version(ctx context.Context) (int64, bool, error) {
	var version int64
	var dirty bool
	err := r.conn.QueryRow(ctx, `SELECT version, dirty FROM public.schema_migrations LIMIT 1`).Scan(&version, &dirty)
	if errors.Is(err, pgx.ErrNoRows) {
		return nilVersion, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("read the schema version: %w", err)
	}
	return version, dirty, nil
}

// As golang-migrate records it: the version a migration moves to, dirty while it runs.
func (r *runner) setVersion(ctx context.Context, version int64, dirty bool) error {
	return pgx.BeginFunc(ctx, r.conn, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `TRUNCATE public.schema_migrations`); err != nil {
			return err
		}
		if version == nilVersion && !dirty {
			return nil
		}
		_, err := tx.Exec(ctx, `INSERT INTO public.schema_migrations (version, dirty) VALUES ($1, $2)`, version, dirty)
		return err
	})
}

func dirtyError(version int64) error {
	return fmt.Errorf("the schema is at version %d and dirty: a migration stopped part way and may have applied some of "+
		"itself. Repair the database, then record the version it is at with force <version>", version)
}

// A migration file holds several statements, run as golang-migrate runs them: one simple query.
func (r *runner) run(ctx context.Context, file, body string) error {
	if strings.TrimSpace(body) == "" {
		return nil
	}
	if _, err := r.conn.Exec(ctx, body); err != nil {
		return sqlError(file, body, err)
	}
	return nil
}

func sqlError(file, body string, err error) error {
	var refused *pgconn.PgError
	if !errors.As(err, &refused) {
		return fmt.Errorf("%s: %w", file, err)
	}
	where := file
	// PostgreSQL counts the position in characters, from 1.
	if runes := []rune(body); refused.Position > 0 && int(refused.Position) <= len(runes) {
		where += fmt.Sprintf(", line %d", strings.Count(string(runes[:refused.Position-1]), "\n")+1)
	}
	if refused.Detail != "" {
		return fmt.Errorf("%s: %w: %s", where, err, refused.Detail)
	}
	return fmt.Errorf("%s: %w", where, err)
}

// Up applies the migrations the database lacks, then the definitions. A newer schema is left as it is: the previous
// release's image runs this job too when it is rolled back to.
func (r *runner) up(ctx context.Context, set Set) error {
	unlock, err := r.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if err := r.ensureVersionTable(ctx); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}
	current, dirty, err := r.version(ctx)
	if err != nil {
		return err
	}
	if dirty {
		return dirtyError(current)
	}
	if current > set.head() {
		fmt.Fprintf(r.out, "the schema is at version %d, newer than this binary's %d: nothing applied\n", current, set.head())
		return nil
	}
	if current != nilVersion && set.index(current) < 0 {
		return fmt.Errorf("the schema is at version %d, which this binary does not ship", current)
	}
	changed := false
	for _, step := range set.Steps {
		if step.Version <= current {
			continue
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("stopped before %s: %w", step.Name, context.Cause(ctx))
		}
		// A migration that started finishes: a stop between its statements would leave it dirty.
		started, whole := time.Now(), context.WithoutCancel(ctx)
		if err := r.setVersion(whole, step.Version, true); err != nil {
			return fmt.Errorf("record version %d as dirty: %w", step.Version, err)
		}
		if err := r.run(whole, step.Name+".up.sql", step.Up); err != nil {
			return fmt.Errorf("%w; version %d stays dirty", err, step.Version)
		}
		if err := r.setVersion(whole, step.Version, false); err != nil {
			return fmt.Errorf("record version %d as clean: %w", step.Version, err)
		}
		fmt.Fprintf(r.out, "applied %s (%s)\n", step.Name, time.Since(started).Round(time.Millisecond))
		changed = true
	}
	applied, err := r.applyDefinitions(ctx, set.Definitions)
	if err != nil {
		return err
	}
	if !changed && !applied {
		fmt.Fprintf(r.out, "no change: the schema is at version %d\n", set.head())
	}
	return nil
}

const definitionsTable = `CREATE TABLE IF NOT EXISTS public.schema_definitions (
	name text PRIMARY KEY,
	checksum text NOT NULL,
	applied_at timestamptz NOT NULL DEFAULT now()
)`

// The statements that drop each object of a kind named $1 in public; none when there is none. triggers/ is the layout
// before each trigger moved into its function's file, which a database upgraded from it still records.
var dropStatements = map[string]string{
	"functions": `SELECT format('DROP FUNCTION public.%I(%s)', p.proname, pg_get_function_identity_arguments(p.oid))
	                FROM pg_proc p WHERE p.pronamespace = 'public'::regnamespace AND p.proname = $1`,
	"views": `SELECT format('DROP VIEW public.%I', c.relname)
	            FROM pg_class c WHERE c.relnamespace = 'public'::regnamespace AND c.relkind = 'v' AND c.relname = $1`,
	"triggers": `SELECT format('DROP TRIGGER %I ON public.%I', t.tgname, c.relname)
	               FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid
	              WHERE c.relnamespace = 'public'::regnamespace AND NOT t.tgisinternal AND t.tgname = $1`,
}

// The triggers that run a function of public named $1, and whether this transaction wrote each.
const runningTriggers = `
SELECT t.tgname, c.relname, age(t.xmin) = 0 FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid
  JOIN pg_proc p ON p.oid = t.tgfoid
 WHERE c.relnamespace = 'public'::regnamespace AND NOT t.tgisinternal
   AND p.pronamespace = 'public'::regnamespace AND p.proname = $1`

// CREATE OR REPLACE keeps a function's or a view's comments and grants: the statements that clear them, so a changed
// file's own are all the object keeps, as on a fresh install. The schema owner's default privileges give PUBLIC nothing.
var resetStatements = map[string]string{
	"functions": `
		SELECT format('COMMENT ON FUNCTION %s IS NULL', p.oid::regprocedure)
		  FROM pg_proc p WHERE p.pronamespace = 'public'::regnamespace AND p.proname = $1
		   AND obj_description(p.oid, 'pg_proc') IS NOT NULL
		UNION
		SELECT format('REVOKE ALL ON FUNCTION %s FROM %s', p.oid::regprocedure,
		              CASE WHEN a.grantee = 0 THEN 'PUBLIC' ELSE quote_ident(a.grantee::regrole::text) END)
		  FROM pg_proc p CROSS JOIN LATERAL aclexplode(p.proacl) a
		 WHERE p.pronamespace = 'public'::regnamespace AND p.proname = $1 AND a.grantee <> p.proowner`,
	"views": `
		SELECT format('COMMENT ON VIEW public.%I IS NULL', c.relname)
		  FROM pg_class c WHERE c.relnamespace = 'public'::regnamespace AND c.relkind = 'v' AND c.relname = $1
		   AND obj_description(c.oid, 'pg_class') IS NOT NULL
		UNION
		SELECT format('COMMENT ON COLUMN public.%I.%I IS NULL', c.relname, a.attname)
		  FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0
		 WHERE c.relnamespace = 'public'::regnamespace AND c.relkind = 'v' AND c.relname = $1
		   AND col_description(c.oid, a.attnum) IS NOT NULL
		UNION
		SELECT format('REVOKE ALL ON TABLE public.%I FROM %s', c.relname,
		              CASE WHEN a.grantee = 0 THEN 'PUBLIC' ELSE quote_ident(a.grantee::regrole::text) END)
		  FROM pg_class c CROSS JOIN LATERAL aclexplode(c.relacl) a
		 WHERE c.relnamespace = 'public'::regnamespace AND c.relkind = 'v' AND c.relname = $1
		   AND a.grantee <> c.relowner`,
}

const presentObjects = `
SELECT 'functions/' || proname FROM pg_proc WHERE pronamespace = 'public'::regnamespace
UNION ALL
SELECT 'views/' || relname FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relkind = 'v'
UNION ALL
SELECT 'triggers/' || c.relname || '.' || t.tgname FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid
 WHERE c.relnamespace = 'public'::regnamespace AND NOT t.tgisinternal`

// Reports whether it applied or dropped any definition. With none shipped and none recorded it creates nothing.
func (r *runner) applyDefinitions(ctx context.Context, definitions []Definition) (bool, error) {
	recorded, err := r.recordedDefinitions(ctx)
	if err != nil {
		return false, err
	}
	if recorded == nil {
		if len(definitions) == 0 {
			return false, nil
		}
		if _, err := r.conn.Exec(ctx, definitionsTable); err != nil {
			return false, fmt.Errorf("create schema_definitions: %w", err)
		}
	}
	present := map[string]bool{}
	rows, _ := r.conn.Query(ctx, presentObjects)
	var object string
	if _, err := pgx.ForEachRow(rows, []any{&object}, func() error {
		present[object] = true
		return nil
	}); err != nil {
		return false, fmt.Errorf("read the functions, views and triggers: %w", err)
	}
	// The file each shipped trigger is made by, keyed <table>.<name>, and by its name, which a trigger file of the
	// earlier layout records alone.
	makes := map[string]string{}
	var pending []Definition
	for _, definition := range definitions {
		// A migration may drop what a definition made: a view it rebuilds, a trigger on a table it recreates.
		missing := !present[definition.Kind+"/"+definition.Object]
		for _, trigger := range definition.Triggers {
			makes[trigger.Table+"."+trigger.Name], makes[trigger.Name] = definition.Path, definition.Path
			missing = missing || !present["triggers/"+trigger.Table+"."+trigger.Name]
		}
		if recorded[definition.Path] != definition.Checksum || missing {
			pending = append(pending, definition)
		}
	}
	// undefined_table: a view reading a later view that readsFirst could not see.
	changed, err := r.settle(ctx, pending, "42P01", "applied", func(ctx context.Context, definition Definition) error {
		return r.applyDefinition(ctx, definition, makes)
	})
	if err != nil {
		return changed, err
	}
	shipped := map[string]bool{}
	for _, definition := range definitions {
		shipped[definition.Path] = true
	}
	var gone []Definition
	var moved []string
	for name := range recorded {
		if shipped[name] {
			continue
		}
		kind, file, _ := strings.Cut(name, "/")
		object := strings.TrimSuffix(file, ".sql")
		// Its trigger lives on, in a shipped function's file that replaced it in place: never dropped for the move.
		if kind == "triggers" && makes[object] != "" {
			moved = append(moved, name)
			continue
		}
		gone = append(gone, Definition{Path: name, Kind: kind, Object: object})
	}
	if len(moved) > 0 {
		if _, err := r.conn.Exec(ctx, `DELETE FROM public.schema_definitions WHERE name = ANY($1)`, moved); err != nil {
			return changed, fmt.Errorf("forget the trigger files whose triggers moved: %w", err)
		}
		slices.Sort(moved)
		for _, name := range moved {
			object := strings.TrimSuffix(strings.TrimPrefix(name, "triggers/"), ".sql")
			fmt.Fprintf(r.out, "moved definition %s to %s\n", name, makes[object])
		}
		changed = true
	}
	slices.SortFunc(gone, func(a, b Definition) int { return applyOrder(b, a) })
	if gone, err = r.readersFirst(ctx, gone); err != nil {
		return changed, err
	}
	// dependent_objects_still_exist: a view another view reads that the catalog did not name, or a shipped view reads.
	dropped, err := r.settle(ctx, gone, "2BP01", "dropped", r.dropDefinition)
	return changed || dropped, err
}

// Which public view reads which, from each view's rule.
const viewReads = `
SELECT DISTINCT reader.relname, read.relname
  FROM pg_rewrite rule
  JOIN pg_depend dependency ON dependency.classid = 'pg_rewrite'::regclass AND dependency.objid = rule.oid
                           AND dependency.refclassid = 'pg_class'::regclass
  JOIN pg_class reader ON reader.oid = rule.ev_class
  JOIN pg_class read ON read.oid = dependency.refobjid
 WHERE reader.relkind = 'v' AND read.relkind = 'v' AND read.oid <> reader.oid
   AND reader.relnamespace = 'public'::regnamespace AND read.relnamespace = 'public'::regnamespace`

// Each gone view after the gone views that read it, else in the order given: a view dropped while another reads it is
// refused, which PostgreSQL logs as an ERROR.
func (r *runner) readersFirst(ctx context.Context, gone []Definition) ([]Definition, error) {
	if slices.IndexFunc(gone, func(d Definition) bool { return d.Kind == "views" }) < 0 {
		return gone, nil
	}
	readers := map[string][]string{}
	rows, _ := r.conn.Query(ctx, viewReads)
	var reader, read string
	if _, err := pgx.ForEachRow(rows, []any{&reader, &read}, func() error {
		readers[read] = append(readers[read], reader)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read which views read which: %w", err)
	}
	ordered := make([]Definition, 0, len(gone))
	placed := map[string]bool{}
	var place func(Definition)
	place = func(definition Definition) {
		if placed[definition.Path] {
			return
		}
		placed[definition.Path] = true
		for _, other := range gone {
			if definition.Kind == "views" && other.Kind == "views" && slices.Contains(readers[definition.Object], other.Object) {
				place(other)
			}
		}
		ordered = append(ordered, definition)
	}
	for _, definition := range gone {
		place(definition)
	}
	return ordered, nil
}

// Runs step on each definition in its own transaction. One refused with code waits for the next pass, which runs
// after the others; a pass that settles none returns the first refusal.
func (r *runner) settle(ctx context.Context, definitions []Definition, code, done string,
	step func(context.Context, Definition) error) (bool, error) {
	changed := false
	for len(definitions) > 0 {
		var waiting []Definition
		var first error
		for _, definition := range definitions {
			if err := ctx.Err(); err != nil {
				return changed, fmt.Errorf("stopped before definition %s: %w", definition.Path, context.Cause(ctx))
			}
			err := step(context.WithoutCancel(ctx), definition)
			var refused *pgconn.PgError
			// deadlock_detected: a writer took the tables of a file's triggers in another order, and PostgreSQL rolled
			// the file back whole.
			for attempt := 1; attempt < 3 && errors.As(err, &refused) && refused.Code == "40P01"; attempt++ {
				fmt.Fprintf(r.out, "definition %s deadlocked with another session: running it again\n", definition.Path)
				err = step(context.WithoutCancel(ctx), definition)
			}
			if errors.As(err, &refused) && refused.Code == code {
				waiting = append(waiting, definition)
				if first == nil {
					first = err
				}
				continue
			}
			if err != nil {
				return changed, err
			}
			fmt.Fprintf(r.out, "%s definition %s\n", done, definition.Path)
			changed = true
		}
		if len(waiting) == len(definitions) {
			return changed, first
		}
		definitions = waiting
	}
	return changed, nil
}

// nil when schema_definitions does not exist.
func (r *runner) recordedDefinitions(ctx context.Context) (map[string]string, error) {
	var exists bool
	if err := r.conn.QueryRow(ctx, `SELECT to_regclass('public.schema_definitions') IS NOT NULL`).Scan(&exists); err != nil {
		return nil, fmt.Errorf("look for schema_definitions: %w", err)
	}
	if !exists {
		return nil, nil
	}
	recorded := map[string]string{}
	rows, _ := r.conn.Query(ctx, `SELECT name, checksum FROM public.schema_definitions`)
	var name, checksum string
	if _, err := pgx.ForEachRow(rows, []any{&name, &checksum}, func() error {
		recorded[name] = checksum
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read schema_definitions: %w", err)
	}
	return recorded, nil
}

// makes names the file that makes each shipped trigger.
func (r *runner) applyDefinition(ctx context.Context, definition Definition, makes map[string]string) error {
	return pgx.BeginFunc(ctx, r.conn, func(tx pgx.Tx) error {
		// As pg_restore does: a SQL function may name a view that is applied after it.
		if _, err := tx.Exec(ctx, `SET LOCAL check_function_bodies = off`); err != nil {
			return err
		}
		if err := each(ctx, tx, resetStatements[definition.Kind], definition.Object); err != nil {
			return fmt.Errorf("clear definition %s's comments and grants: %w", definition.Path, err)
		}
		// The function, then its triggers, in this one transaction: no trigger is missing between the two.
		if _, err := tx.Exec(ctx, definition.Body); err != nil {
			return sqlError("definitions/"+definition.Path, definition.Body, err)
		}
		// The path names the object, or a later release could not drop it.
		var made int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM (`+dropStatements[definition.Kind]+`) objects`,
			definition.Object).Scan(&made); err != nil {
			return err
		}
		if made == 0 || (made > 1 && definition.Kind != "functions") {
			return fmt.Errorf("definitions/%s left %d %s named %s in public, want one", definition.Path, made,
				definition.Kind, definition.Object)
		}
		running, written, err := triggersRunning(ctx, tx, definition.Object)
		if err != nil {
			return err
		}
		for _, trigger := range definition.Triggers {
			if !slices.Contains(running, trigger) {
				return fmt.Errorf("definitions/%s makes trigger %s on public.%s, which does not run public.%s: a "+
					"trigger goes in the file of the function it runs", definition.Path, trigger.Name, trigger.Table,
					definition.Object)
			}
		}
		// A function's file is the home of every trigger that runs it: one no shipped file makes any more goes.
		for i, trigger := range running {
			switch {
			case makes[trigger.Table+"."+trigger.Name] != "":
			case written[i]:
				return fmt.Errorf("definitions/%s makes trigger %s on public.%s in a form fiatless migrate does not "+
					"read: write CREATE OR REPLACE TRIGGER %s ... ON public.%s", definition.Path, trigger.Name,
					trigger.Table, trigger.Name, trigger.Table)
			default:
				if err := dropTrigger(ctx, tx, trigger); err != nil {
					return fmt.Errorf("drop trigger %s, which no definition makes: %w", trigger.Name, err)
				}
			}
		}
		_, err = tx.Exec(ctx, `INSERT INTO public.schema_definitions (name, checksum) VALUES ($1, $2)
			ON CONFLICT (name) DO UPDATE SET checksum = EXCLUDED.checksum, applied_at = now()`,
			definition.Path, definition.Checksum)
		return err
	})
}

// written[i] says whether this transaction wrote running[i].
func triggersRunning(ctx context.Context, tx pgx.Tx, function string) (running []Trigger, written []bool, err error) {
	rows, _ := tx.Query(ctx, runningTriggers, function)
	var trigger Trigger
	var wrote bool
	if _, err := pgx.ForEachRow(rows, []any{&trigger.Name, &trigger.Table, &wrote}, func() error {
		running, written = append(running, trigger), append(written, wrote)
		return nil
	}); err != nil {
		return nil, nil, fmt.Errorf("read the triggers that run public.%s: %w", function, err)
	}
	return running, written, nil
}

func dropTrigger(ctx context.Context, tx pgx.Tx, trigger Trigger) error {
	_, err := tx.Exec(ctx, "DROP TRIGGER "+pgx.Identifier{trigger.Name}.Sanitize()+" ON "+
		pgx.Identifier{"public", trigger.Table}.Sanitize())
	return err
}

func (r *runner) dropDefinition(ctx context.Context, definition Definition) error {
	return pgx.BeginFunc(ctx, r.conn, func(tx pgx.Tx) error {
		if err := drop(ctx, tx, definition); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM public.schema_definitions WHERE name = $1`, definition.Path)
		return err
	})
}

func drop(ctx context.Context, tx pgx.Tx, definition Definition) error {
	query, known := dropStatements[definition.Kind]
	if !known {
		return fmt.Errorf("schema_definitions records %s, which is no function, view or trigger", definition.Path)
	}
	if definition.Kind == "functions" {
		// Its triggers went with its file.
		running, _, err := triggersRunning(ctx, tx, definition.Object)
		if err != nil {
			return err
		}
		for _, trigger := range running {
			if err := dropTrigger(ctx, tx, trigger); err != nil {
				return fmt.Errorf("drop definition %s's trigger %s: %w", definition.Path, trigger.Name, err)
			}
		}
	}
	if err := each(ctx, tx, query, definition.Object); err != nil {
		return fmt.Errorf("drop definition %s: %w", definition.Path, err)
	}
	return nil
}

// Runs each statement query answers for object.
func each(ctx context.Context, tx pgx.Tx, query, object string) error {
	rows, _ := tx.Query(ctx, query, object)
	statements, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, statement := range statements {
		if _, err := tx.Exec(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

// Down rolls back count migrations, every one when count is 0, for proofs and development: production moves forward.
func (r *runner) down(ctx context.Context, set Set, count int) error {
	unlock, err := r.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if err := r.ensureVersionTable(ctx); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}
	current, dirty, err := r.version(ctx)
	if err != nil {
		return err
	}
	if dirty {
		return dirtyError(current)
	}
	if current == nilVersion {
		fmt.Fprintln(r.out, "no migration is applied: nothing to roll back")
		return nil
	}
	at := set.index(current)
	if at < 0 {
		return fmt.Errorf("the schema is at version %d, which this binary does not ship: roll it back with the "+
			"binary that applied it", current)
	}
	if count == 0 {
		count = at + 1
	}
	if count > at+1 {
		return fmt.Errorf("down %d asks for more than the %d migrations applied", count, at+1)
	}
	for _, step := range set.Steps[at+1-count : at+1] {
		if !step.HasDown {
			return fmt.Errorf("migration %s has no down file", step.Name)
		}
	}
	for i := at; i > at-count; i-- {
		step, target := set.Steps[i], nilVersion
		if i > 0 {
			target = set.Steps[i-1].Version
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("stopped before rolling back %s: %w", step.Name, context.Cause(ctx))
		}
		started, whole := time.Now(), context.WithoutCancel(ctx)
		if err := r.setVersion(whole, target, true); err != nil {
			return fmt.Errorf("record version %d as dirty: %w", target, err)
		}
		if err := r.run(whole, step.Name+".down.sql", step.Down); err != nil {
			return fmt.Errorf("%w; version %d stays dirty", err, target)
		}
		if err := r.setVersion(whole, target, false); err != nil {
			return fmt.Errorf("record version %d as clean: %w", target, err)
		}
		fmt.Fprintf(r.out, "rolled back %s (%s)\n", step.Name, time.Since(started).Round(time.Millisecond))
	}
	// Back to nothing: the definitions the downs left go after them, so a down that refuses leaves every rule in place.
	if count == at+1 {
		if _, err := r.applyDefinitions(context.WithoutCancel(ctx), nil); err != nil {
			return err
		}
	}
	return nil
}

// Force records a version as clean and runs nothing, as golang-migrate's force does.
func (r *runner) force(ctx context.Context, version int64) error {
	unlock, err := r.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if err := r.ensureVersionTable(ctx); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}
	if err := r.setVersion(ctx, version, false); err != nil {
		return fmt.Errorf("record version %d: %w", version, err)
	}
	fmt.Fprintf(r.out, "recorded version %d as clean; nothing was run\n", version)
	return nil
}

func (r *runner) printVersion(ctx context.Context) error {
	var exists bool
	if err := r.conn.QueryRow(ctx, `SELECT to_regclass('public.schema_migrations') IS NOT NULL`).Scan(&exists); err != nil {
		return fmt.Errorf("look for schema_migrations: %w", err)
	}
	current, dirty := nilVersion, false
	if exists {
		var err error
		if current, dirty, err = r.version(ctx); err != nil {
			return err
		}
	}
	switch {
	case current == nilVersion:
		fmt.Fprintln(r.out, "no migration is applied")
	case dirty:
		fmt.Fprintf(r.out, "%d (dirty)\n", current)
	default:
		fmt.Fprintln(r.out, current)
	}
	return nil
}
