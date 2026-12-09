package guards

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

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// AdminForth builds its SELECT from these declarations, and nothing else checks them against the schema.
var (
	consoleTablePattern   = regexp.MustCompile(`(?m)^\s*table:\s*"([a-z_0-9]+)"`)
	consoleColumnPattern  = regexp.MustCompile(`(?m)^\s*name:\s*"([a-z_0-9]+)"`)
	consoleVirtualPattern = regexp.MustCompile(`(?m)^\s*virtual:\s*true`)
)

// Braces are balanced by hand: nested objects like showIn defeat a regexp and hide `virtual: true`.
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
	db := testutil.NewPostgresDB(t)

	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate this test's own file")
	}
	resources := filepath.Join(thisFile, "..", "..", "..", "..",
		"frontend", "admin-app", "src", "resources")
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

	if checked < 10 {
		t.Fatalf("only %d console resources were checked; the resource directory "+
			"at %s is not being read", checked, resources)
	}
	fmt.Fprintf(os.Stderr, "console resources checked against the catalog: %d\n", checked)
}
