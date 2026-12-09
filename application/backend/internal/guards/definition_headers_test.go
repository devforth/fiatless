package guards

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The mechanism a header names first: how the rule holds under concurrency, or that it reads and decides nothing.
var headerMechanisms = []string{
	"unique index", "row lock", "advisory lock", "table lock", "re-check only", "kept total", "console", "stamp",
	"reject", "read only",
}

var headerLine = regexp.MustCompile(`^-- (Rule|Mechanism|Without it): (.+)$`)

// The header a definition file opens with, its three fields joined as its COMMENT ON carries them.
func definitionHeader(t *testing.T, path, body string) string {
	t.Helper()
	var fields []string
	lines := strings.Split(body, "\n")
	for i, want := range []string{"Rule", "Mechanism", "Without it"} {
		var match []string
		for len(lines) > 0 && match == nil {
			if strings.HasPrefix(lines[0], "--   ") && len(fields) > 0 {
				fields[len(fields)-1] += " " + strings.TrimSpace(lines[0][5:])
				lines = lines[1:]
				continue
			}
			match = headerLine.FindStringSubmatch(lines[0])
			if match == nil {
				break
			}
			lines = lines[1:]
		}
		if match == nil || match[1] != want {
			t.Errorf("%s: field %d of its header is not %q: open the file with -- Rule:, -- Mechanism: and "+
				"-- Without it:, continued on lines that start with --   ", path, i+1, want)
			return ""
		}
		fields = append(fields, match[1]+": "+match[2])
	}
	for len(lines) > 0 && strings.HasPrefix(lines[0], "--   ") {
		fields[2] += " " + strings.TrimSpace(lines[0][5:])
		lines = lines[1:]
	}
	mechanism := strings.TrimPrefix(fields[1], "Mechanism: ")
	if !slices.ContainsFunc(headerMechanisms, func(word string) bool { return strings.HasPrefix(mechanism, word) }) {
		t.Errorf("%s: the mechanism %q starts with none of %v", path, mechanism, headerMechanisms)
	}
	return strings.Join(fields, " ")
}

var commentStatement = regexp.MustCompile(`(?s)\nCOMMENT ON (?:FUNCTION|TRIGGER|VIEW) .*? IS\n((?:    '(?:[^']|'')*'\n)+?)` +
	`    '(?:[^']|'')*';\n`)

// The text of each COMMENT ON in a file: adjacent literals, one per line, concatenate.
func definitionComments(body string) []string {
	var texts []string
	for _, statement := range commentStatement.FindAllString(body, -1) {
		var text strings.Builder
		for _, literal := range regexp.MustCompile(`'((?:[^']|'')*)'`).FindAllStringSubmatch(
			statement[strings.Index(statement, " IS\n"):], -1) {
			text.WriteString(strings.ReplaceAll(literal[1], "''", "'"))
		}
		texts = append(texts, text.String())
	}
	return texts
}

var (
	sectionStart = regexp.MustCompile(`(?m)^-- Rule: `)
	createObject = regexp.MustCompile(`(?m)^(?:CREATE OR REPLACE (FUNCTION|VIEW) public\.|CREATE (?:OR REPLACE )?` +
		`(?:CONSTRAINT )?(TRIGGER) )([a-z_][a-z0-9_]*)`)
)

// A file's objects, each from its header to the next: a function's overloads share one, each of its triggers has its own.
func definitionSections(t *testing.T, path, body string) map[string]string {
	t.Helper()
	starts := sectionStart.FindAllStringIndex(body, -1)
	if len(starts) == 0 || starts[0][0] != 0 {
		t.Errorf("%s: open the file with its object's header", path)
		return nil
	}
	sections := map[string]string{}
	for i, start := range starts {
		end := len(body)
		if i+1 < len(starts) {
			end = starts[i+1][0]
		}
		section := body[start[0]:end]
		objects := map[string]bool{}
		for _, made := range createObject.FindAllStringSubmatch(section, -1) {
			objects[strings.ToLower(made[1]+made[2])+"s/"+made[3]] = true
		}
		if len(objects) != 1 {
			t.Errorf("%s: header %d heads %d objects, want one: %v", path, i+1, len(objects), objects)
			continue
		}
		for object := range objects {
			sections[object] = section
		}
	}
	return sections
}

// Every function, trigger and view states its rule, how the rule holds and what breaks without it, in its file and,
// through its COMMENT ON, in the catalog (\df+, \d+): one text, so the schema map, psql and the file agree.
func TestEveryDefinitionCarriesItsHeaderInItsFileAndTheCatalog(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(testutil.MigrationsDir(t), "definitions", "*", "*.sql"))
	if err != nil || len(files) < 190 {
		t.Fatalf("found %d definition files (%v): the walk no longer sees the definitions", len(files), err)
	}
	headers := map[string]string{}
	for _, path := range files {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for object, section := range definitionSections(t, path, string(raw)) {
			header := definitionHeader(t, path, section)
			comments := definitionComments(section)
			if len(comments) == 0 {
				t.Errorf("%s: no COMMENT ON carries %s's header into the catalog", path, object)
			}
			for _, comment := range comments {
				if comment != header {
					t.Errorf("%s: %s's COMMENT ON says\n%q\nbut its header says\n%q", path, object, comment, header)
				}
			}
			if _, twice := headers[object]; twice {
				t.Errorf("%s: %s has a header in another file too", path, object)
			}
			headers[object] = header
		}
	}
	if len(headers) < 400 {
		t.Fatalf("read %d objects' headers: the sections no longer split as the files do", len(headers))
	}

	db := testutil.NewPostgresDB(t)
	var catalog []struct {
		Object  string `gorm:"column:object"`
		Comment string `gorm:"column:comment"`
	}
	if err := db.Raw(`
		SELECT 'functions/' || p.proname AS object, COALESCE(obj_description(p.oid, 'pg_proc'), '') AS comment
		  FROM pg_proc p WHERE p.pronamespace = 'public'::regnamespace
		UNION ALL
		SELECT 'triggers/' || t.tgname, COALESCE(obj_description(t.oid, 'pg_trigger'), '')
		  FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid
		 WHERE c.relnamespace = 'public'::regnamespace AND NOT t.tgisinternal
		UNION ALL
		SELECT 'views/' || c.relname, COALESCE(obj_description(c.oid, 'pg_class'), '')
		  FROM pg_class c WHERE c.relnamespace = 'public'::regnamespace AND c.relkind = 'v'
	`).Scan(&catalog).Error; err != nil {
		t.Fatalf("read the catalog's comments: %v", err)
	}
	named := map[string]bool{}
	for _, object := range catalog {
		named[object.Object] = true
	}
	for object := range headers {
		if !named[object] {
			t.Errorf("%s has a header in a definition file, but the catalog holds no such object", object)
		}
	}
	for _, object := range catalog {
		if header, ok := headers[object.Object]; !ok {
			t.Errorf("%s is in the catalog but no definition file heads it", object.Object)
		} else if object.Comment != header {
			t.Errorf("%s: the catalog's comment\n%q\ndiffers from its file's header\n%q", object.Object,
				object.Comment, header)
		}
	}
}

var triggerStatement = regexp.MustCompile(`(?ms)^(DROP TRIGGER IF EXISTS ([a-z_][a-z0-9_]*) ON public\.([a-z_][a-z0-9_]*);\n)?` +
	`CREATE (OR REPLACE )?(CONSTRAINT )?TRIGGER ([a-z_][a-z0-9_]*)\s.*?\bON public\.([a-z_][a-z0-9_]*)\s.*?` +
	`\bEXECUTE FUNCTION ([a-z_.]+)\(`)

// A trigger lives in the file of the function it runs, and is replaced there in place when the file changes:
// CREATE OR REPLACE TRIGGER, or, for a constraint trigger, which PostgreSQL cannot replace, a DROP just before its
// CREATE in the same file. A trigger on a built-in function lives in the versioned migration that adds it.
func TestEveryTriggerLivesInTheFileOfTheFunctionItRuns(t *testing.T) {
	dir := testutil.MigrationsDir(t)
	files, err := filepath.Glob(filepath.Join(dir, "definitions", "*", "*.sql"))
	if err != nil {
		t.Fatal(err)
	}
	homes := map[string]string{}
	for _, path := range files {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		home := "public." + strings.TrimSuffix(filepath.Base(path), ".sql")
		for _, made := range triggerStatement.FindAllStringSubmatch(string(raw), -1) {
			dropped, constraint, name, table := made[1] != "", made[5] != "", made[6], made[7]
			switch {
			case filepath.Base(filepath.Dir(path)) != "functions" || made[8] != home:
				t.Errorf("%s: trigger %s runs %s: move it to that function's file", path, name, made[8])
			case constraint && (!dropped || made[2] != name || made[3] != table):
				t.Errorf("%s: constraint trigger %s: drop it on the line before its CREATE, as PostgreSQL cannot "+
					"replace it: DROP TRIGGER IF EXISTS %s ON public.%s;", path, name, name, table)
			case !constraint && (made[4] == "" || dropped):
				t.Errorf("%s: trigger %s: make it with CREATE OR REPLACE TRIGGER alone, which keeps it in place", path,
					name)
			}
			homes[table+"."+name] = path
		}
	}
	if len(homes) < 200 {
		t.Fatalf("read %d triggers from the definition files: the statement no longer matches them", len(homes))
	}
	migrations, err := filepath.Glob(filepath.Join(dir, "*.up.sql"))
	if err != nil {
		t.Fatal(err)
	}
	var versioned strings.Builder
	for _, path := range migrations {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		versioned.Write(raw)
	}
	var catalog []struct {
		Table   string `gorm:"column:relname"`
		Name    string `gorm:"column:tgname"`
		BuiltIn bool   `gorm:"column:built_in"`
	}
	if err := testutil.NewPostgresDB(t).Raw(`
		SELECT c.relname, t.tgname, p.pronamespace <> 'public'::regnamespace AS built_in
		  FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid JOIN pg_proc p ON p.oid = t.tgfoid
		 WHERE c.relnamespace = 'public'::regnamespace AND NOT t.tgisinternal`).Scan(&catalog).Error; err != nil {
		t.Fatalf("read the catalog's triggers: %v", err)
	}
	for _, trigger := range catalog {
		if trigger.BuiltIn {
			if !strings.Contains(versioned.String(), "TRIGGER "+trigger.Name+" ") {
				t.Errorf("trigger %s on %s runs a built-in function: add it in a versioned migration", trigger.Name,
					trigger.Table)
			}
		} else if homes[trigger.Table+"."+trigger.Name] == "" {
			t.Errorf("trigger %s on %s is in the catalog, but no definition file makes it", trigger.Name, trigger.Table)
		}
	}
}

// A SET clause stops the planner inlining a SQL function; these set none and call only built-ins and qualified names.
var inlinedFunctions = map[string]string{
	"effect_address_spelling": "the movement counts and the gap outflow view call it once per row",
}

var (
	sqlComment = regexp.MustCompile(`--[^\n]*`)
	sqlString  = regexp.MustCompile(`'(?:[^']|'')*'`)
	readsTable = regexp.MustCompile(`(?i)\b(?:FROM|JOIN|UPDATE|INTO)\s+([a-z_][a-z0-9_]*)\b\s*([.(]?)`)
	rowType    = regexp.MustCompile(`(?i)(?:^|[^.\w])([a-z_][a-z0-9_]*)%ROWTYPE`)
	dollarTag  = regexp.MustCompile(`\bAS (\$[A-Za-z_]*\$)`)
	callsName  = regexp.MustCompile(`(?i)(?:^|[^.\w])([a-z_][a-z0-9_]*)\s*\(`)
)

// One search_path for every function, pg_catalog first so no public object shadows a built-in; one dollar tag; and
// every table, view and function of the schema named public.<name>, so no session or temporary object can stand in.
func TestEveryDefinitionPinsOneSearchPathAndNamesItsObjectsQualified(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	var pins []struct {
		Name   string `gorm:"column:proname"`
		Config string `gorm:"column:config"`
	}
	if err := db.Raw(`
		SELECT p.proname, COALESCE((SELECT setting FROM unnest(p.proconfig) AS setting
		                            WHERE setting LIKE 'search_path=%'), '') AS config
		  FROM pg_proc p WHERE p.pronamespace = 'public'::regnamespace`).Scan(&pins).Error; err != nil {
		t.Fatalf("read the functions' settings: %v", err)
	}
	for _, pin := range pins {
		want := "search_path=pg_catalog, public"
		if _, inlined := inlinedFunctions[pin.Name]; inlined {
			want = ""
		}
		if pin.Config != want {
			t.Errorf("%s sets %q, want %q", pin.Name, pin.Config, want)
		}
	}
	var names []string
	if err := db.Raw(`
		SELECT relname FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relkind IN ('r', 'v', 'p')
		UNION SELECT proname FROM pg_proc WHERE pronamespace = 'public'::regnamespace`).Scan(&names).Error; err != nil {
		t.Fatalf("read the schema's names: %v", err)
	}
	objects := map[string]bool{}
	for _, name := range names {
		objects[name] = true
	}
	files, _ := filepath.Glob(filepath.Join(testutil.MigrationsDir(t), "definitions", "*", "*.sql"))
	for _, path := range files {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, tag := range dollarTag.FindAllStringSubmatch(string(raw), -1) {
			if tag[1] != "$$" {
				t.Errorf("%s quotes its body with %s: use $$", path, tag[1])
			}
		}
		code := sqlString.ReplaceAllString(sqlComment.ReplaceAllString(string(raw), ""), "''")
		for _, read := range readsTable.FindAllStringSubmatch(code, -1) {
			if objects[strings.ToLower(read[1])] && read[2] != "." {
				t.Errorf("%s names %s without its schema: public.%s", path, read[1], read[1])
			}
		}
		for _, row := range rowType.FindAllStringSubmatch(code, -1) {
			if objects[strings.ToLower(row[1])] {
				t.Errorf("%s names %s%%ROWTYPE without its schema", path, row[1])
			}
		}
		for _, call := range callsName.FindAllStringSubmatch(code, -1) {
			if objects[strings.ToLower(call[1])] {
				t.Errorf("%s calls %s without its schema", path, call[1])
			}
		}
	}
}

// fiatless migrate applies definitions with check_function_bodies off, as pg_restore does, so a body that does not
// parse installs cleanly and fails only when the statement first runs. Every body is validated here, parse included.
func TestEveryFunctionBodyParses(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	var functions []struct {
		Name      string `gorm:"column:name"`
		Validator string `gorm:"column:validator"`
	}
	if err := db.Raw(`
		SELECT p.oid::regprocedure::text AS name, l.lanvalidator::regproc::text AS validator
		  FROM pg_proc p JOIN pg_language l ON l.oid = p.prolang
		 WHERE p.pronamespace = 'public'::regnamespace AND l.lanname IN ('plpgsql', 'sql')
		 ORDER BY 1`).Scan(&functions).Error; err != nil {
		t.Fatalf("read the functions: %v", err)
	}
	if len(functions) < 150 {
		t.Fatalf("read %d functions: the query no longer sees the schema", len(functions))
	}
	for _, function := range functions {
		err := db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec(`SET LOCAL check_function_bodies = on`).Error; err != nil {
				return err
			}
			return tx.Exec(`SELECT `+function.Validator+`(?::regprocedure)`, function.Name).Error
		})
		if err != nil {
			t.Errorf("%s does not parse: %v", function.Name, err)
		}
	}
}
