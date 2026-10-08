package schemaupgrade

import (
	"regexp"
	"slices"
	"testing"
)

const moneyAlertIndexesSlug = "_the_money_not_moving_alerts_read_by_index"

// prove-reversible runs by hand; this holds the rollback to its up in every suite run.
func TestTheMoneyAlertIndexRollbackDropsExactlyWhatItsUpCreates(t *testing.T) {
	names := func(pattern, migration string) []string {
		var found []string
		for _, match := range regexp.MustCompile(pattern).FindAllStringSubmatch(migrationText(t, migration), -1) {
			found = append(found, match[1])
		}
		slices.Sort(found)
		return found
	}
	created := names(`(?m)^CREATE INDEX (\w+)$`, migrationBySlug(t, moneyAlertIndexesSlug, "up"))
	dropped := names(`(?m)^DROP INDEX public\.(\w+);$`, migrationBySlug(t, moneyAlertIndexesSlug, "down"))
	if len(created) == 0 {
		t.Fatal("the up creates no index; the comparison would pass vacuously")
	}
	if !slices.Equal(created, dropped) {
		t.Errorf("the up creates %v, but the rollback drops %v", created, dropped)
	}
}
