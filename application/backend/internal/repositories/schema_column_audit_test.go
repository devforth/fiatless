package repositories_test

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

// insertColumnListPattern captures `INSERT INTO <table> ( <columns> )` from a raw
// SQL string in a test file.
var insertColumnListPattern = regexp.MustCompile(
	`(?is)INSERT\s+INTO\s+(?:public\.)?"?(\w+)"?\s*\(([^)]*?)\)\s*(?:VALUES|SELECT)`)

var bareColumnPattern = regexp.MustCompile(`^\w+$`)

// TestNoTestInsertNamesAMissingColumn is a meta-test, and it exists because two
// real tests in this package were vacuous for exactly this reason.
//
// A negative database test -- one whose assertion is "this INSERT must be
// refused" -- passes when the INSERT fails for ANY reason. A misspelled column
// raises 42703 before the statement ever reaches the constraint or trigger under
// test, so the test reports success having verified nothing.
// TestChainIdentityPairingFailsClosedBothWays did this twice over
// (`chain_sync_checkpoint_id` for `checkpoint_id`, then a `created_at` that does
// not exist) and had never once reached the pairing rule it was named for.
//
// Asserting on the error's substance is the per-test fix, and every negative test
// here should do that. This is the backstop: it cannot be forgotten in a new
// test, because it scans them all.
func TestNoTestInsertNamesAMissingColumn(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	var rows []struct {
		TableName  string `gorm:"column:table_name"`
		ColumnName string `gorm:"column:column_name"`
	}
	if err := db.Raw(`
		SELECT table_name, column_name
		  FROM information_schema.columns
		 WHERE table_schema = 'public'
	`).Scan(&rows).Error; err != nil {
		t.Fatalf("read the schema: %v", err)
	}
	if len(rows) == 0 {
		t.Fatal("the schema dump is empty, so this audit would pass vacuously")
	}
	schema := make(map[string]map[string]bool)
	for _, row := range rows {
		if schema[row.TableName] == nil {
			schema[row.TableName] = map[string]bool{}
		}
		schema[row.TableName][row.ColumnName] = true
	}

	root := ".."
	var findings []string
	checked := 0
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, "_test.go") {
			return err
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, match := range insertColumnListPattern.FindAllSubmatchIndex(source, -1) {
			table := string(source[match[2]:match[3]])
			columns, known := schema[table]
			if !known {
				// Not a schema table: a CTE, a temporary table, or an alias.
				continue
			}
			checked++
			var unknown []string
			for _, raw := range strings.Split(string(source[match[4]:match[5]]), ",") {
				name := strings.Trim(strings.TrimSpace(raw), `"`)
				if name == "" || !bareColumnPattern.MatchString(name) {
					continue
				}
				if !columns[name] {
					unknown = append(unknown, name)
				}
			}
			if len(unknown) > 0 {
				line := 1 + strings.Count(string(source[:match[0]]), "\n")
				findings = append(findings, strings.TrimPrefix(path, "../")+
					":"+strconv.Itoa(line)+": "+table+" has no column(s): "+
					strings.Join(unknown, ", "))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk the test tree: %v", err)
	}
	if checked == 0 {
		t.Fatal("no INSERT statements were checked, so this audit is not doing anything")
	}
	if len(findings) > 0 {
		sort.Strings(findings)
		t.Fatalf("%d test INSERT(s) name a column the schema does not have, so any "+
			"negative assertion on them passes on a typo:\n  %s",
			len(findings), strings.Join(findings, "\n  "))
	}
	t.Logf("audited %d test INSERT statements against the live schema", checked)
}
