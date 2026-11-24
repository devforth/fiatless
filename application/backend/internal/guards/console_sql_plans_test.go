package guards

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"fiatless/internal/testutil"
)

// Every SQL statement the console runs, planned as the console's own role on a migrated schema: a dropped column, a
// renamed relation or a withdrawn grant fails here instead of on a console page. Static statements are read from the
// console's TypeScript; the lists api/wallets.ts builds at run time come from api/wallets.sql.json, which the console's
// own test keeps equal to every shape those lists can run.

const consolePlanRoot = "../../../frontend/admin-app/"

// The one source allowed to build a statement at run time, and where its every shape is listed.
const (
	consolePlanBuilder = "api/wallets.ts"
	consolePlanShapes  = "api/wallets.sql.json"
)

// The console writes SQL keywords in capitals; "Delete checked" is a label.
var consolePlanStatementStart = regexp.MustCompile(`^\s*(SELECT|WITH|INSERT|UPDATE|DELETE)\s`)

type consolePlanLiteral struct {
	text    string
	dynamic bool
}

type consolePlanStatement struct{ where, sql string }

// The string and template literals of a TypeScript source; a template holding ${...} is dynamic. Comments and regular
// expressions are skipped, well enough for the console's own sources.
func consolePlanLiterals(source string) []consolePlanLiteral {
	var literals []consolePlanLiteral
	previous := byte('(')
	for i := 0; i < len(source); {
		c := source[i]
		switch {
		case c == '/' && i+1 < len(source) && source[i+1] == '/':
			for i < len(source) && source[i] != '\n' {
				i++
			}
			continue
		case c == '/' && i+1 < len(source) && source[i+1] == '*':
			end := strings.Index(source[i+2:], "*/")
			if end < 0 {
				return literals
			}
			i += end + 4
			continue
		case c == '/' && strings.IndexByte("(,=:[!&|?{};", previous) >= 0:
			i = consolePlanSkipRegex(source, i)
		case c == '"' || c == '\'':
			end := consolePlanQuoted(source, i)
			literals = append(literals, consolePlanLiteral{text: source[i+1 : end-1]})
			i = end
		case c == '`':
			end, dynamic := consolePlanTemplate(source, i)
			literals = append(literals, consolePlanLiteral{text: source[i+1 : end-1], dynamic: dynamic})
			i = end
		default:
			i++
		}
		if c != ' ' && c != '\t' && c != '\n' && c != '\r' {
			previous = c
		}
	}
	return literals
}

// The index just past a quoted string that starts at start.
func consolePlanQuoted(source string, start int) int {
	quote := source[start]
	for i := start + 1; i < len(source); i++ {
		switch source[i] {
		case '\\':
			i++
		case quote, '\n':
			return i + 1
		}
	}
	return len(source)
}

// The index just past a template that starts at start, and whether it holds a substitution.
func consolePlanTemplate(source string, start int) (int, bool) {
	dynamic := false
	for i := start + 1; i < len(source); i++ {
		switch {
		case source[i] == '\\':
			i++
		case source[i] == '`':
			return i + 1, dynamic
		case source[i] == '$' && i+1 < len(source) && source[i+1] == '{':
			dynamic = true
			i = consolePlanSubstitution(source, i+2) - 1
		}
	}
	return len(source), dynamic
}

// The index just past the } that closes a substitution whose expression starts at start.
func consolePlanSubstitution(source string, start int) int {
	depth := 1
	for i := start; i < len(source); {
		switch source[i] {
		case '{':
			depth++
		case '}':
			if depth--; depth == 0 {
				return i + 1
			}
		case '"', '\'':
			i = consolePlanQuoted(source, i)
			continue
		case '`':
			i, _ = consolePlanTemplate(source, i)
			continue
		}
		i++
	}
	return len(source)
}

func consolePlanSkipRegex(source string, start int) int {
	inClass := false
	for i := start + 1; i < len(source); i++ {
		switch source[i] {
		case '\\':
			i++
		case '[':
			inClass = true
		case ']':
			inClass = false
		case '/':
			if !inClass {
				return i + 1
			}
		case '\n':
			return i
		}
	}
	return len(source)
}

// Every statement the console's server code can run: its api/, resources/ and top-level modules, tests left out.
func consolePlanStatements(t *testing.T) []consolePlanStatement {
	t.Helper()
	var files []string
	for _, dir := range []string{"", "api/", "resources/"} {
		names, err := filepath.Glob(consolePlanRoot + dir + "*.ts")
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range names {
			if !strings.HasSuffix(name, ".test.ts") && !strings.HasSuffix(name, ".e2e.ts") {
				files = append(files, strings.TrimPrefix(name, consolePlanRoot))
			}
		}
	}
	sort.Strings(files)
	var statements []consolePlanStatement
	for _, file := range files {
		source, err := os.ReadFile(consolePlanRoot + file)
		if err != nil {
			t.Fatal(err)
		}
		for _, literal := range consolePlanLiterals(string(source)) {
			if !consolePlanStatementStart.MatchString(literal.text) {
				continue
			}
			if literal.dynamic {
				if file != consolePlanBuilder {
					t.Errorf("%s builds a statement at run time; plan its every shape as %s does:\n%s", file, consolePlanShapes, literal.text)
				}
				continue
			}
			statements = append(statements, consolePlanStatement{where: file, sql: literal.text})
		}
	}
	raw, err := os.ReadFile(consolePlanRoot + consolePlanShapes)
	if err != nil {
		t.Fatal(err)
	}
	var shapes map[string]string
	if err := json.Unmarshal(raw, &shapes); err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(shapes))
	for name := range shapes {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		statements = append(statements, consolePlanStatement{where: consolePlanShapes + ": " + name, sql: shapes[name]})
	}
	return statements
}

func TestEveryConsoleStatementPlansAsTheConsoleRole(t *testing.T) {
	statements := consolePlanStatements(t)
	// Anti-vacuity: a scan that lost its way would plan a handful and pass.
	counts := map[string]int{}
	for _, statement := range statements {
		counts[strings.SplitN(statement.where, ":", 2)[0]]++
	}
	for file, least := range map[string]int{"api/catalog.ts": 6, "api/overview.ts": 9, "resources/withdrawals.ts": 4, consolePlanShapes: 30} {
		if counts[file] < least {
			t.Errorf("%s gave %d statements, want at least %d; all: %v", file, counts[file], least, counts)
		}
	}
	if len(statements) < 100 {
		t.Fatalf("found %d console statements, want at least 100: %v", len(statements), counts)
	}

	stop, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start shared postgres: %v", err)
	}
	t.Cleanup(stop)
	db := testutil.NewPostgresDB(t)
	testutil.WithPostgresRole(t, db, testutil.PostgresAdminRole, func(console *gorm.DB) {
		// Control: planning checks the grants, so a raw money table the console may not read is refused.
		var refused *pgconn.PgError
		if err := console.Exec("EXPLAIN (GENERIC_PLAN) SELECT id FROM public.chain_effects WHERE id = $1").Error; !errors.As(err, &refused) || refused.Code != "42501" {
			t.Errorf("planning a table without a grant = %v, want 42501: the check proves nothing", err)
		}
		for _, statement := range statements {
			if err := console.Exec("EXPLAIN (GENERIC_PLAN) " + statement.sql).Error; err != nil {
				t.Errorf("%s does not plan as %s: %v\n%s", statement.where, testutil.PostgresAdminRole, err, statement.sql)
			}
		}
	})
}
