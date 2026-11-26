package schemaupgrade

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	schemahead "fiatless"
	"fiatless/internal/migrate"
	"fiatless/internal/testutil"
)

// The suite runs on a template built file by file; a deploy builds the schema with fiatless migrate.
func TestTheMigrateJobBuildsTheSchemaTheSuiteRunsOn(t *testing.T) {
	t.Parallel()
	dsn := testutil.NewEmptyPostgresDatabase(t)
	var out bytes.Buffer
	if err := migrate.Main(context.Background(), schemahead.Migrations, &out, []string{"-database", dsn}); err != nil {
		t.Fatalf("fiatless migrate: %v\n%s", err, out.String())
	}
	migrated, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if raw, err := migrated.DB(); err == nil {
		defer raw.Close()
	}
	template := testutil.NewPostgresDB(t)

	compared := 0
	for _, probe := range catalogProbes {
		want, got := probeRows(t, template, probe), probeRows(t, migrated, probe)
		compared += len(want)
		if !slices.Equal(got, want) {
			t.Errorf("%s differ between the template and fiatless migrate's database:\n%s", probe.name, diffRows(want, got))
		}
	}
	// 9,690 rows at version 171.
	if compared < 5000 {
		t.Fatalf("the probes read %d catalog rows; they no longer see the schema", compared)
	}
}

func probeRows(t *testing.T, db *gorm.DB, probe catalogProbe) []string {
	t.Helper()
	var rows []string
	if err := db.Raw(probe.query).Scan(&rows).Error; err != nil {
		t.Fatalf("probe %s: %v", probe.name, err)
	}
	slices.Sort(rows)
	return rows
}

func diffRows(want, got []string) string {
	var lines []string
	for _, row := range want {
		if !slices.Contains(got, row) {
			lines = append(lines, "  template only: "+row)
		}
	}
	for _, row := range got {
		if !slices.Contains(want, row) {
			lines = append(lines, "  migrate only:  "+row)
		}
	}
	return strings.Join(lines[:min(len(lines), 20)], "\n")
}
