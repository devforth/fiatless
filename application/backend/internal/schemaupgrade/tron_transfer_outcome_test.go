package schemaupgrade

import (
	"path/filepath"
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

const (
	tronTransferSlug   = "_a_tron_payout_settles_on_its_transfer_and_a_refused_token_pays_nothing."
	opStackFeeVersion  = "63_an_op_stack_fee_overrun_is_recorded_not_refused.up.sql"
	reinclusionVersion = "65_a_payout_takes_the_outcome_of_its_reinclusion.up.sql"
	postingGuard       = "FUNCTION public.validate_project_asset_posting_reference() RETURNS trigger"
	reorgCaseGuard     = "FUNCTION public.protect_outbound_canonical_reorg_case() RETURNS trigger"
)

// Found by slug, so a renumbering at merge cannot orphan the test.
func tronTransferMigration(t *testing.T, direction string) string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(testutil.MigrationsDir(t), "*"+tronTransferSlug+direction+".sql"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("the Tron transfer %s migration: %v %v", direction, matches, err)
	}
	return filepath.Base(matches[0])
}

// The guards it replaces, each with where it was installed and how its body ends.
var tronTransferGuards = []struct{ installed, signature, end string }{
	{opStackFeeVersion, postingGuard, "\n$_$;"},
	{reinclusionVersion, lifecycleGuard, "\n$function$;"},
	{reinclusionVersion, reorgCaseGuard, "\n$$;"},
}

// prove-reversible cannot see this: its up-one re-applies the guards before the dump.
func TestTheTronTransferRollbackRestoresEachGuardVerbatim(t *testing.T) {
	down := tronTransferMigration(t, "down")
	for _, guard := range tronTransferGuards {
		installed := migrationFunction(t, guard.installed, guard.signature, guard.end)
		if restored := migrationFunction(t, down, guard.signature, guard.end); installed != restored {
			t.Errorf("the rollback does not restore %s verbatim.\n%s installed:\n%s\n\nthe rollback restores:\n%s",
				guard.signature, guard.installed, installed, restored)
		}
	}
}

// The guards are long and copied by hand: each may change where a Tron outcome is read, and nothing else.
func TestTheTronTransferGuardsChangeOnlyTheirOutcome(t *testing.T) {
	up := tronTransferMigration(t, "up")
	edits := [][]struct{ was, now string }{{
		{"                END IF;\n            END IF;\n        ELSIF NEW.role = 'network_fee' THEN\n",
			"                END IF;\n            END IF;\n" +
				"            -- A Tron call can succeed and move nothing: only its transfer proves a Tron payout paid.\n" +
				"            IF EXISTS (\n" +
				"                SELECT 1\n" +
				"                  FROM public.chain_runtime_identities AS identity\n" +
				"                 WHERE identity.blockchain_id = NEW.blockchain_id\n" +
				"                   AND identity.namespace = 'tron'\n" +
				"            ) AND NOT public.withdrawal_transfer_delivered(NEW.withdrawal_id, withdrawal_transaction_id) THEN\n" +
				"                RAISE EXCEPTION 'Tron principal settlement requires exact canonical paired transfer effects'\n" +
				"                    USING ERRCODE = '23514';\n" +
				"            END IF;\n" +
				"        ELSIF NEW.role = 'network_fee' THEN\n"},
		{"            IF NOT sender_proved OR\n",
			"            -- A Tron success that moved nothing failed: its fee posts beside a failed payout.\n" +
				"            transaction_succeeded := public.withdrawal_transaction_outcome(NEW.withdrawal_id, withdrawal_transaction_id);\n" +
				"            IF NOT sender_proved OR\n"},
	}, {
		{"               AND landed.succeeded = (NEW.status = 'confirmed'));\n",
			"               AND public.withdrawal_transaction_outcome(OLD.id, landed.id) = (NEW.status = 'confirmed'));\n"},
	}, {
		{"               AND withdrawal.status = CASE WHEN transaction.succeeded THEN 'confirmed' ELSE 'failed' END\n",
			"               AND withdrawal.status = CASE WHEN public.withdrawal_transaction_outcome(NEW.withdrawal_id, transaction.id)\n" +
				"                                            THEN 'confirmed' ELSE 'failed' END\n"},
		{"               AND transaction.succeeded <> (NEW.former_withdrawal_status = 'confirmed')\n",
			"               AND public.withdrawal_transaction_outcome(NEW.withdrawal_id, transaction.id)\n" +
				"                   <> (NEW.former_withdrawal_status = 'confirmed')\n"},
	}}
	for index, guard := range tronTransferGuards {
		expected := migrationFunction(t, guard.installed, guard.signature, guard.end)
		for _, edit := range edits[index] {
			if strings.Count(expected, edit.was) != 1 {
				t.Fatalf("%s: %q is not in %s once", guard.signature, edit.was, guard.installed)
			}
			expected = strings.Replace(expected, edit.was, edit.now, 1)
		}
		if repaired := migrationFunction(t, up, guard.signature, guard.end); repaired != expected {
			t.Errorf("%s is not %s's with only its outcome changed:\n%s", guard.signature, guard.installed, repaired)
		}
	}
}
