package schemaupgrade

import (
	"path/filepath"
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

const receiptOutcomeGuard = "FUNCTION public.protect_chain_transaction_receipt_outcome() RETURNS trigger"

// Found by name, whatever version number the migration ends up with.
func reinclusionOutcomeMigration(t *testing.T, direction string) string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(testutil.MigrationsDir(t),
		"*_a_reinclusion_elsewhere_carries_its_own_outcome."+direction+".sql"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("want exactly one %s migration for the re-inclusion outcome, found %v (%v)", direction, matches, err)
	}
	return filepath.Base(matches[0])
}

// prove-reversible cannot see this: its up-one re-applies the guard before the dump.
func TestTheReinclusionOutcomeRollbackRestoresTheGuardVerbatim(t *testing.T) {
	installed := migrationFunction(t, baselineFunctions, receiptOutcomeGuard, "\n$$;")
	restored := migrationFunction(t, reinclusionOutcomeMigration(t, "down"), receiptOutcomeGuard, "\n$$;")
	if installed != restored {
		t.Errorf("the rollback does not restore the receipt outcome guard verbatim.\n"+
			"version 8 installed:\n%s\n\nthe rollback restores:\n%s", installed, restored)
	}
}

// The guard keeps refusing every other change of a known outcome: only the re-inclusion arm is new.
func TestTheReinclusionOutcomeGuardOnlyAdmitsAReinclusionElsewhere(t *testing.T) {
	const was = "       NEW.succeeded IS DISTINCT FROM OLD.succeeded THEN\n"
	const now = "       NEW.succeeded IS DISTINCT FROM OLD.succeeded AND\n" +
		"       NOT (OLD.state = 'reverted' AND NEW.state = 'detected' AND\n" +
		"            NEW.succeeded IS NOT NULL AND NEW.inclusion_block_hash IS NOT NULL) THEN\n"
	baseline := migrationFunction(t, baselineFunctions, receiptOutcomeGuard, "\n$$;")
	repaired := migrationFunction(t, reinclusionOutcomeMigration(t, "up"), receiptOutcomeGuard, "\n$$;")
	if strings.Count(baseline, was) != 1 || strings.Replace(baseline, was, now, 1) != repaired {
		t.Errorf("the repaired guard is not version 8's with only the re-inclusion arm added:\n%s", repaired)
	}
}
