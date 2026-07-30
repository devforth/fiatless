package schemaupgrade

import (
	"testing"

	"gorm.io/gorm"

	"fiatless/internal/testutil"
)

// TestTheXRPLAbsenceProofIsCallableByRuntimeAndNotVacuous carries forward the one
// property TestPinnedHistoricalUpgradeMatchesFreshInstall asserted that nothing else
// did.
//
// That test replayed the in-place-edited historical migrations and required the
// upgraded database to converge with a fresh install. The convergence half is now
// TestCompactBaselineMatchesTheAuditedStream's job, and the versions it replayed are
// gone. This half is not about any version: it is a live guarantee about the schema a
// fresh install gets, and it was asserted in exactly one place.
//
// Why it matters for money. xrpl_signed_send_is_provably_absent is what the XRPL
// withdrawal lane consults before it signs again. A catalog row proves the function
// exists; it does not prove the RUNTIME role may call it, and a function the runtime
// cannot EXECUTE fails the lane closed at the worst moment. Worse, a function that
// answered TRUE for a withdrawal it knows nothing about would be vacuously permissive
// — it would license re-signing an unrelated withdrawal, which is a double send.
//
// So both halves are asserted here: that runtime can call it at all, and that it says
// FALSE for a withdrawal with no XRPL intent. The second is what makes the first
// non-vacuous.
func TestTheXRPLAbsenceProofIsCallableByRuntimeAndNotVacuous(t *testing.T) {
	t.Cleanup(startPostgres(t))
	db := testutil.NewPostgresDB(t)

	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtimeDB *gorm.DB) {
		var provablyAbsent bool
		// An unknown withdrawal has no XRPL intent at all, and the function requires
		// at least one — so FALSE is the correct answer, and getting it back proves
		// the function exists, runs, and is EXECUTE-able as runtime.
		if err := runtimeDB.Raw(`
			SELECT public.xrpl_signed_send_is_provably_absent(
				'00000000-0000-0000-0000-0000000000ff'::uuid,
				'00000000-0000-0000-0000-0000000000fe'::uuid)`).
			Scan(&provablyAbsent).Error; err != nil {
			t.Fatalf("runtime call of xrpl_signed_send_is_provably_absent: %v", err)
		}
		if provablyAbsent {
			t.Error("xrpl_signed_send_is_provably_absent returned true for a " +
				"withdrawal with no XRPL intent; that vacuous true would let an " +
				"unrelated withdrawal be re-signed")
		}
	})

	// asset_activation_jobs was dropped by migration 66 and must not come back
	// through the baseline: it was an obsolete queue whose presence made the
	// activation path ambiguous.
	var activationJobsExist bool
	if err := db.Raw(`SELECT to_regclass('public.asset_activation_jobs') IS NOT NULL`).
		Scan(&activationJobsExist).Error; err != nil {
		t.Fatalf("read asset_activation_jobs presence: %v", err)
	}
	if activationJobsExist {
		t.Error("asset_activation_jobs exists in the compact baseline; " +
			"migration 66's removal was lost in the squash")
	}
}
