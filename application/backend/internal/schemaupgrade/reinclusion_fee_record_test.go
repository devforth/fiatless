package schemaupgrade

import (
	"regexp"
	"sort"
	"strings"
	"testing"
)

const reinclusionFeeSlug = "_a_reincluded_sweep_leg_records_its_fee"

// prove-reversible compares whole schemas; this names what the rollback owes: exactly what the up added.
func TestTheReincludedFeeRollbackDropsWhatItsUpAdded(t *testing.T) {
	up := migrationText(t, migrationBySlug(t, reinclusionFeeSlug, "up"))
	down := migrationText(t, migrationBySlug(t, reinclusionFeeSlug, "down"))
	names := func(text, pattern string) string {
		var found []string
		for _, match := range regexp.MustCompile(pattern).FindAllStringSubmatch(text, -1) {
			found = append(found, match[1])
		}
		sort.Strings(found)
		return strings.Join(found, ",")
	}
	addedColumns, droppedColumns := names(up, `ADD COLUMN (\w+)`), names(down, `DROP COLUMN (\w+)`)
	addedChecks, droppedChecks := names(up, `ADD CONSTRAINT (\w+)`), names(down, `DROP CONSTRAINT (\w+)`)
	if addedColumns != "reinclusion_fee_amount,reinclusion_fee_posting_id" || droppedColumns != addedColumns {
		t.Errorf("the up adds columns %q and the rollback drops %q", addedColumns, droppedColumns)
	}
	if addedChecks == "" || droppedChecks != addedChecks {
		t.Errorf("the up adds constraints %q and the rollback drops %q", addedChecks, droppedChecks)
	}
	if !strings.Contains(down, "refusing to roll back the v1 baseline") {
		t.Error("the rollback does not carry the evidence guard a head's down needs")
	}
}
