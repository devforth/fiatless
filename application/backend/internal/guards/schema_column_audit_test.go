package guards

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

var insertColumnListPattern = regexp.MustCompile(
	`(?is)INSERT\s+INTO\s+(?:public\.)?"?(\w+)"?\s*\(([^)]*?)\)\s*(?:VALUES|SELECT)`)

var bareColumnPattern = regexp.MustCompile(`^\w+$`)

// A negative INSERT test passes on a misspelled column (42703), so every test INSERT's columns must exist.
func TestNoTestInsertNamesAMissingColumn(t *testing.T) {
	t.Parallel()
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
		// Test files, and the fixtures that tests share from testutil and each <package>test.
		support := filepath.Base(filepath.Dir(path))
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, "_test.go") &&
			!(strings.HasSuffix(path, ".go") && (support == "testutil" || strings.HasSuffix(support, "test"))) {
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
