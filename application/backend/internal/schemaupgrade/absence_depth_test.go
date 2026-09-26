package schemaupgrade

import (
	"os"
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

const (
	absenceDepthSlug   = "_absence_is_proven_below_the_reorg_depth"
	sweepLegTrigger    = "FUNCTION public.protect_evm_sweep_leg_execution()"
	tronSweepExpiry    = "FUNCTION public.tron_sweep_expiration_has_passed(checked_intent_id uuid) RETURNS boolean"
	tronAbsenceProof   = "FUNCTION public.tron_signed_send_is_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) RETURNS boolean"
	chainTimeExpiry    = "43_sweeps_expire_on_chain_time_and_end_on_a_failed_top_up.up.sql"
	withdrawalAbsences = "31_every_family_proves_its_withdrawal_absence.up.sql"
	reversalNotLanding = "44_a_reverted_xrpl_send_is_not_a_landing.up.sql"
)

// By slug, not version: the version is renumbered at merge.
func absenceDepthMigration(t *testing.T, direction string) string {
	t.Helper()
	entries, err := os.ReadDir(testutil.MigrationsDir(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), absenceDepthSlug+"."+direction+".sql") {
			return entry.Name()
		}
	}
	t.Fatalf("no %s migration named *%s", direction, absenceDepthSlug)
	return ""
}

// prove-reversible cannot see this: its up-one re-applies the migration before the dump.
func TestTheAbsenceDepthRollbackRestoresEveryProofVerbatim(t *testing.T) {
	down := absenceDepthMigration(t, "down")
	for _, tc := range []struct{ installed, signature, end string }{
		{chainTimeExpiry, sweepLegTrigger, "\n$function$;"},
		{chainTimeExpiry, tronSweepExpiry, "\n$$;"},
		{withdrawalAbsences, tronAbsenceProof, "\n$$;"},
		{reversalNotLanding, xrplAbsenceProof, "\n$$;"},
	} {
		installed := migrationFunction(t, tc.installed, tc.signature, tc.end)
		restored := migrationFunction(t, down, tc.signature, tc.end)
		if installed != restored {
			t.Errorf("the rollback does not restore %s verbatim.\n%s installed:\n%s\n\nthe rollback restores:\n%s",
				tc.signature, tc.installed, installed, restored)
		}
	}
	const drop = "DROP FUNCTION public.tron_chain_time_has_passed(" +
		"checked_blockchain_id uuid, checked_instant timestamp with time zone);"
	if !strings.Contains(migrationText(t, down), drop) {
		t.Error("the rollback leaves the Tron chain-time helper behind")
	}
}

// Both bodies are copied by hand: the XRPL window may move by one ledger and nothing else may change.
func TestTheXRPLWindowMovesOneLedgerAndNothingElse(t *testing.T) {
	up := absenceDepthMigration(t, "up")
	for _, tc := range []struct{ installed, signature, end, old, new string }{
		{chainTimeExpiry, sweepLegTrigger, "\n$function$;",
			"                           AND checkpoint.next_position > xrpl_last_ledger\n",
			"                           -- One past the last ledger: the scanner may still rewind that one.\n" +
				"                           AND checkpoint.next_position > xrpl_last_ledger + 1\n"},
		{reversalNotLanding, xrplAbsenceProof, "\n$$;",
			"                             AND checkpoint.next_position > intent.last_ledger_sequence\n",
			"                             -- One past the last ledger: the scanner may still rewind that one.\n" +
				"                             AND checkpoint.next_position > intent.last_ledger_sequence + 1\n"},
	} {
		installed := migrationFunction(t, tc.installed, tc.signature, tc.end)
		replaced := migrationFunction(t, up, tc.signature, tc.end)
		if strings.Count(installed, tc.old) != 1 || strings.Replace(installed, tc.old, tc.new, 1) != replaced {
			t.Errorf("%s is not %s's with only the XRPL margin moved:\n%s", tc.signature, tc.installed, replaced)
		}
	}
}
