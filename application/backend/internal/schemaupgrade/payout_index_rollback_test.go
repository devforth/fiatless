package schemaupgrade

import (
	"errors"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"gorm.io/gorm"

	"fiatless/internal/testutil"
)

const payoutIndexSlug = "_the_payout_lists_and_gauges_read_payouts_by_index."

// prove-reversible cannot see this: its up-one recreates the indexes before the dump. Each index the rollback restores
// is, in the catalog, what the last earlier migration that created it made.
func TestThePayoutIndexRollbackRestoresEachPriorDefinition(t *testing.T) {
	matches, err := filepath.Glob(filepath.Join(testutil.MigrationsDir(t), "*"+payoutIndexSlug+"down.sql"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("the payout index rollback: %v %v", matches, err)
	}
	down := filepath.Base(matches[0])
	version, err := strconv.Atoi(down[:strings.Index(down, "_")])
	if err != nil {
		t.Fatal(err)
	}
	earlier := upMigrationsBefore(t, version)
	created := func(name string) string {
		pattern := regexp.MustCompile(`(?s)CREATE INDEX ` + name + `\b.*?;`)
		for index := len(earlier) - 1; index >= 0; index-- {
			if found := pattern.FindString(migrationText(t, earlier[index])); found != "" {
				return found
			}
		}
		t.Fatalf("no migration before %s creates %s", down, name)
		return ""
	}
	definitions := func(tx *gorm.DB) map[string]string {
		var rows []struct{ Indexname, Indexdef string }
		if err := tx.Raw(`SELECT indexname, indexdef FROM pg_indexes WHERE schemaname = 'public' AND indexname IN ?`,
			[]string{"idx_withdrawals_listing", "idx_withdrawals_completed"}).Scan(&rows).Error; err != nil {
			t.Fatal(err)
		}
		found := map[string]string{}
		for _, row := range rows {
			found[row.Indexname] = row.Indexdef
		}
		return found
	}
	rolledBack := errors.New("rolled back")
	err = testutil.NewPostgresDB(t).Transaction(func(tx *gorm.DB) error {
		beforeOldSweepSchemaDrop(t, tx)
		raised := definitions(tx)
		mustExec(t, tx, migrationBody(t, down))
		restored := definitions(tx)
		for _, name := range []string{"idx_withdrawals_listing", "idx_withdrawals_completed"} {
			mustExec(t, tx, "DROP INDEX public."+name)
			mustExec(t, tx, created(name))
		}
		prior := definitions(tx)
		for _, name := range []string{"idx_withdrawals_listing", "idx_withdrawals_completed"} {
			if prior[name] == "" || raised[name] == prior[name] {
				t.Errorf("%s is %q before the rollback and %q before the upgrade: the rollback restores nothing", name,
					raised[name], prior[name])
			}
			if restored[name] != prior[name] {
				t.Errorf("the rollback restores %s as\n%s\nwant\n%s", name, restored[name], prior[name])
			}
		}
		return rolledBack
	})
	if !errors.Is(err, rolledBack) {
		t.Fatalf("roll the payout indexes back: %v", err)
	}
}
