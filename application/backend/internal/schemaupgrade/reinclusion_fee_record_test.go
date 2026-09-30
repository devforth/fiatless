package schemaupgrade

import (
	"regexp"
	"sort"
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

const reinclusionFeeSlug = "_a_reincluded_sweep_leg_records_its_fee"

// A re-inclusion's fee is written only as its case resolves on the chain's word, as a whole, finite, unsigned amount.
func TestAReincludedSweepFeeIsRecordedOnlyByTheReinclusionThatEndsItsCase(t *testing.T) {
	t.Cleanup(startPostgres(t))
	db := testutil.NewPostgresDB(t)
	const constraint = "ck_evm_sweep_canonical_reorg_cases_reinclusion_fee"
	var definition string
	if err := db.Raw(`SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname = ?`,
		constraint).Scan(&definition).Error; err != nil || !strings.HasPrefix(definition, "CHECK ") {
		t.Fatalf("%s = %q, %v; want a CHECK", constraint, definition, err)
	}
	const posting = "0b8e4d4c-8f3e-4c52-9c6f-1f7d2b6a9e01"
	for _, test := range []struct {
		amount, posting, status, superseded string
		admitted                            bool
	}{
		{"", "", "open", "", true},
		{"", "", "resolved", "operator_closed", true},
		{"0.000063", posting, "resolved", "", true},
		{"0.000063", "", "resolved", "", true},
		{"0", "", "resolved", "", true},
		{"0.000063", posting, "open", "", false},
		{"0.000063", posting, "reappeared", "", false},
		{"0.000063", posting, "operator_attention", "", false},
		{"0.000063", posting, "resolved", "operator_closed", false},
		{"", posting, "resolved", "", false},
		{"-0.000001", "", "resolved", "", false},
		{"NaN", "", "resolved", "", false},
		{"Infinity", "", "resolved", "", false},
	} {
		// NULL admits a row, so only a definite FALSE is a refusal.
		var refused bool
		if err := db.Raw(`SELECT COALESCE(NOT `+strings.TrimPrefix(definition, "CHECK ")+`, FALSE)
			  FROM (SELECT NULLIF(?, '')::numeric AS reinclusion_fee_amount,
			               NULLIF(?, '')::uuid AS reinclusion_fee_posting_id,
			               ?::varchar AS status, NULLIF(?, '')::varchar AS superseded_reason_code) AS row`,
			test.amount, test.posting, test.status, test.superseded).Scan(&refused).Error; err != nil {
			t.Fatalf("%+v: %v", test, err)
		}
		if refused == test.admitted {
			t.Errorf("%s on %+v: refused=%v, want %v", constraint, test, refused, !test.admitted)
		}
	}
}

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
