package schemaupgrade

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

// The console reads Postgres directly: every resource in
// application/frontend/admin-app/resources declares a table and a list of
// columns, and AdminForth builds its SELECT from them. A column that does not
// exist is not caught by tsc, by the console's own suite, or by anything in
// the Go tree -- `audit_events.api_key_id` was declared for a column that went
// with the api_keys table, and both suites stayed green.
//
// This asks the catalog on a built database, which is the only authority: the
// migration text cannot answer it, because a later migration can drop a column
// an earlier one created.
var (
	consoleTablePattern   = regexp.MustCompile(`(?m)^\s*table:\s*"([a-z_0-9]+)"`)
	consoleColumnPattern  = regexp.MustCompile(`(?m)^\s*name:\s*"([a-z_0-9]+)"`)
	consoleVirtualPattern = regexp.MustCompile(`(?m)^\s*virtual:\s*true`)
)

// declaredColumns returns the storage-backed column names a resource declares.
// A column object may contain nested objects -- `showIn: { ... }` is on most of
// them -- so the object's extent is found by balancing braces, not by a regexp:
// a non-greedy `[^{}]*` stops at the first inner brace and reports every
// virtual column as real.
func declaredColumns(source []byte) []string {
	var columns []string
	for _, match := range consoleColumnPattern.FindAllSubmatchIndex(source, -1) {
		name := string(source[match[2]:match[3]])
		open := bytes.LastIndexByte(source[:match[0]], '{')
		if open < 0 {
			continue
		}
		depth, end := 0, -1
		for i := open; i < len(source); i++ {
			switch source[i] {
			case '{':
				depth++
			case '}':
				depth--
				if depth == 0 {
					end = i
				}
			}
			if end >= 0 {
				break
			}
		}
		if end < 0 {
			end = len(source) - 1
		}
		if consoleVirtualPattern.Match(source[open : end+1]) {
			continue
		}
		columns = append(columns, name)
	}
	return columns
}

func TestConsoleResourceColumnsExistInTheSchema(t *testing.T) {
	t.Cleanup(startPostgres(t))
	db := testutil.NewPostgresDB(t)

	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate this test's own file")
	}
	resources := filepath.Join(thisFile, "..", "..", "..", "..",
		"frontend", "admin-app", "resources")
	entries, err := os.ReadDir(resources)
	if err != nil {
		t.Fatalf("read the console resource directory: %v", err)
	}

	checked := 0
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".ts") ||
			strings.HasSuffix(entry.Name(), ".test.ts") {
			continue
		}
		source, err := os.ReadFile(filepath.Join(resources, entry.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", entry.Name(), err)
		}
		table := consoleTablePattern.FindSubmatch(source)
		if table == nil {
			continue // a resource over a view or a custom page declares no table
		}
		tableName := string(table[1])

		var actual []string
		if err := db.Raw(`
			SELECT column_name FROM information_schema.columns
			 WHERE table_schema = 'public' AND table_name = ?
		`, tableName).Scan(&actual).Error; err != nil {
			t.Fatalf("read the columns of %s: %v", tableName, err)
		}
		if len(actual) == 0 {
			t.Errorf("%s declares table %q, which the schema does not have",
				entry.Name(), tableName)
			continue
		}
		exists := map[string]bool{}
		for _, column := range actual {
			exists[column] = true
		}

		var missing []string
		for _, column := range declaredColumns(source) {
			if !exists[column] {
				missing = append(missing, column)
			}
		}
		if len(missing) > 0 {
			sort.Strings(missing)
			t.Errorf("%s declares columns %s.%v, which the schema does not have; "+
				"AdminForth builds its SELECT from this list",
				entry.Name(), tableName, missing)
		}
		checked++
	}

	// The directory is read from disk, so a rename or a move that empties it
	// would otherwise leave this test asserting nothing.
	if checked < 10 {
		t.Fatalf("only %d console resources were checked; the resource directory "+
			"at %s is not being read", checked, resources)
	}
	fmt.Fprintf(os.Stderr, "console resources checked against the catalog: %d\n", checked)
}
