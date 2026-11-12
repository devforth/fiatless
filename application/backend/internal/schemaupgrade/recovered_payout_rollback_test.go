package schemaupgrade

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

// The recovered-payout repair restates the posting guard; its rollback must bring back the guard in force before it,
// the previous head's, even after a merge renumbers it past another repair of the same guard. Found by slug.
func TestTheRecoveredPayoutRollbackRestoresThePriorPostingGuard(t *testing.T) {
	const slug, guard = "_a_recovered_payout_settles_without_the_intent_the_restore_lost.",
		"validate_project_asset_posting_reference"
	read := func(direction string) (string, int) {
		t.Helper()
		matches, err := filepath.Glob(filepath.Join(testutil.MigrationsDir(t), "*"+slug+direction+".sql"))
		if err != nil || len(matches) != 1 {
			t.Fatalf("the recovered-payout %s migration: %v %v", direction, matches, err)
		}
		name := filepath.Base(matches[0])
		version, err := strconv.Atoi(name[:strings.Index(name, "_")])
		if err != nil {
			t.Fatal(err)
		}
		text, err := os.ReadFile(matches[0])
		if err != nil {
			t.Fatal(err)
		}
		return string(text), version
	}
	up, version := read("up")
	down, _ := read("down")
	prior := ""
	for _, name := range upMigrationsBefore(t, version) {
		text, err := os.ReadFile(filepath.Join(testutil.MigrationsDir(t), name))
		if err != nil {
			t.Fatal(err)
		}
		if definition := functionDefinition(t, string(text), guard); definition != "" {
			prior = definition
		}
	}
	if prior == "" || functionDefinition(t, down, guard) != prior {
		t.Fatalf("the rollback's %s is not the one in force before version %d", guard, version)
	}
	if functionDefinition(t, up, guard) == prior {
		t.Fatalf("version %d leaves %s as it was", version, guard)
	}
}
