package repositories_test

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

// tableNameMethodPattern captures `func (Receiver) TableName() string { ...
// return "table_name" ... }` from a model source file, one-line or multi-line
// body alike. Every TableName() in internal/models is a bare literal return
// (verified by hand when this test was written); a body that stops matching
// this shape is itself worth a second look, not just a silent skip.
var tableNameMethodPattern = regexp.MustCompile(
	`(?s)func \((\w+)\) TableName\(\) string \{\s*return "([a-z0-9_]+)"\s*\}`)

// TestGormTableNameResolvesToARealTable is the regression guard for the
// deadcode triage rule "never delete a TableName() method": gorm calls
// TableName() through reflection, so deadcode always reports these as
// unreachable, and deleting one silently repoints that model at gorm's
// pluralised default table name — a schema mismatch with no compile error.
//
// Rather than trust a comment to keep that rule alive, this scans
// internal/models for every TableName() method (so a newly added one is
// covered automatically) and asserts the table it names actually exists in
// the live schema. A deleted or mistyped TableName body fails this test
// immediately instead of failing silently in production.
func TestGormTableNameResolvesToARealTable(t *testing.T) {
	modelsDir := filepath.Join("..", "models")
	entries, err := os.ReadDir(modelsDir)
	if err != nil {
		t.Fatalf("read %s: %v", modelsDir, err)
	}

	type binding struct {
		receiver string
		table    string
		file     string
	}
	var bindings []binding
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
			bindings = append(bindings, binding{receiver: match[1], table: match[2], file: entry.Name()})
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
