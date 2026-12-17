package guards

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

var tableNameMethodPattern = regexp.MustCompile(
	`(?s)func \((\w+)\) TableName\(\) string \{\s*return "([a-z0-9_]+)"\s*\}`)

// deadcode reports TableName() unreachable (gorm calls it by reflection); deleting one repoints the model.
func TestGormTableNameResolvesToARealTable(t *testing.T) {
	t.Parallel()
	type binding struct {
		receiver string
		table    string
		file     string
	}
	var bindings []binding
	// The packages that declare table rows: the shared ones in models, one package's own beside it.
	for _, dir := range []string{"models", "confirmationworker"} {
		modelsDir := filepath.Join("..", dir)
		entries, err := os.ReadDir(modelsDir)
		if err != nil {
			t.Fatalf("read %s: %v", modelsDir, err)
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
				continue
			}
			path := filepath.Join(modelsDir, entry.Name())
			source, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read %s: %v", path, err)
			}
			for _, match := range tableNameMethodPattern.FindAllStringSubmatch(string(source), -1) {
				bindings = append(bindings, binding{receiver: match[1], table: match[2], file: dir + "/" + entry.Name()})
			}
		}
	}
	if len(bindings) == 0 {
		t.Fatal("found zero TableName() methods under internal/models, so this guard would pass vacuously")
	}

	db := testutil.NewPostgresDB(t)
	var rows []struct {
		TableName string `gorm:"column:table_name"`
	}
	if err := db.Raw(`
		SELECT table_name
		  FROM information_schema.tables
		 WHERE table_schema = 'public'
	`).Scan(&rows).Error; err != nil {
		t.Fatalf("read the schema: %v", err)
	}
	if len(rows) == 0 {
		t.Fatal("the schema dump is empty, so this guard would pass vacuously")
	}
	liveTables := make(map[string]bool, len(rows))
	for _, row := range rows {
		liveTables[row.TableName] = true
	}

	var findings []string
	for _, b := range bindings {
		if !liveTables[b.table] {
			findings = append(findings, b.file+": "+b.receiver+".TableName() = \""+b.table+
				"\", which does not exist in information_schema.tables")
		}
	}
	if len(findings) > 0 {
		sort.Strings(findings)
		t.Fatalf("%d TableName() method(s) name a table the live schema does not have:\n  %s",
			len(findings), strings.Join(findings, "\n  "))
	}
	t.Logf("verified %d TableName() bindings against the live schema", len(bindings))
}
