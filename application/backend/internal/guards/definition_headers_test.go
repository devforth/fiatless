package guards

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

var triggerStatement = regexp.MustCompile(`(?ms)^(DROP TRIGGER IF EXISTS ([a-z_][a-z0-9_]*) ON public\.([a-z_][a-z0-9_]*);\n)?` +
	`CREATE (OR REPLACE )?(CONSTRAINT )?TRIGGER ([a-z_][a-z0-9_]*)\s.*?\bON public\.([a-z_][a-z0-9_]*)\s.*?` +
	`\bEXECUTE FUNCTION ([a-z_.]+)\(`)

var definitionHeader = regexp.MustCompile(`\A-- Rule: .+\n(--   .+\n)*-- Mechanism: .+\n(--   .+\n)*-- Without it: .+\n`)

// The header stands once, at the top of the file: a trigger's or a COMMENT ON's copy of it would go stale beside it.
func TestEveryDefinitionOpensWithItsOneHeader(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(testutil.MigrationsDir(t), "definitions", "*", "*.sql"))
	if err != nil || len(files) == 0 {
		t.Fatalf("found %d definition files: %v", len(files), err)
	}
	for _, path := range files {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !definitionHeader.Match(raw) || strings.Count(string(raw), "Rule: ") != 1 {
			t.Errorf("%s: open it with one header, -- Rule:, -- Mechanism: and -- Without it:, and repeat it nowhere", path)
		}
	}
}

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
	if len(homes) < 130 {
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
	if len(functions) < 80 {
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
