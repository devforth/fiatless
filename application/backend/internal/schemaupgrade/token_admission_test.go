package schemaupgrade

import (
	"path/filepath"
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

const reservationGuard = "FUNCTION public.enforce_healthy_canonical_checkpoint_for_reservation() RETURNS trigger"

// Found by slug, so a renumbering at merge cannot orphan the test.
func tokenAdmissionMigration(t *testing.T, direction string) string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(testutil.MigrationsDir(t),
		"*_a_payout_outlives_a_token_admission."+direction+".sql"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("the token admission %s migration: %v %v", direction, matches, err)
	}
	return filepath.Base(matches[0])
}

// prove-reversible cannot see this: its up-one re-applies the version before the dump.
func TestTheReservationGuardRollbackRestoresTheBaselineVerbatim(t *testing.T) {
	installed := migrationFunction(t, baselineFunctions, reservationGuard, "\n$_$;")
	restored := migrationFunction(t, tokenAdmissionMigration(t, "down"), reservationGuard, "\n$_$;")
	if installed != restored {
		t.Errorf("the rollback does not restore the reservation guard verbatim.\n"+
			"version 8 installed:\n%s\n\nthe rollback restores:\n%s", installed, restored)
	}
}

// The guard is copied by hand: the version may relax the revision comparison and nothing else.
func TestTheReservationGuardOnlyAdmitsAnEarlierPayoutRevision(t *testing.T) {
	const equal = "           AND checkpoint.allowlist_revision = required_revision\n"
	const atOrAfter = "           AND checkpoint.allowlist_revision >= required_revision\n"
	baseline := migrationFunction(t, baselineFunctions, reservationGuard, "\n$_$;")
	relaxed := migrationFunction(t, tokenAdmissionMigration(t, "up"), reservationGuard, "\n$_$;")
	if strings.Count(baseline, equal) != 1 || strings.Replace(baseline, equal, atOrAfter, 1) != relaxed {
		t.Errorf("the relaxed guard is not version 8's with only the revision comparison changed:\n%s", relaxed)
	}
}
