package guards

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The v1 baseline: the releases page names it and every versioned migration after it.
const baselineVersion = 208

// An operator upgrading reads the releases page, so a migration it does not name reaches them unannounced.
func TestTheReleasesPageNamesEveryMigrationFromTheBaseline(t *testing.T) {
	page, err := os.ReadFile(filepath.Join(operatorPages, "run", "releases.md"))
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(testutil.MigrationsDir(t))
	if err != nil {
		t.Fatal(err)
	}
	named := 0
	for _, entry := range entries {
		migration, isUp := strings.CutSuffix(entry.Name(), ".up.sql")
		version, _, _ := strings.Cut(migration, "_")
		number, err := strconv.Atoi(version)
		if !isUp || err != nil || number < baselineVersion {
			continue
		}
		named++
		if !strings.Contains(string(page), "`"+migration+"`") {
			t.Errorf("operate/run/releases.md does not name migration %s: say what it changes for an operator", migration)
		}
	}
	if named == 0 {
		t.Fatalf("found no migration from version %d on: the migrations moved", baselineVersion)
	}
}
