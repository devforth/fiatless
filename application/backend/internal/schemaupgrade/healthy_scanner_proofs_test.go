package schemaupgrade

import (
	"strings"
	"testing"
)

const (
	healthyScannerSlug = "_absence_is_proven_only_by_a_healthy_scanner"
	solanaAbsenceProof = "FUNCTION public.solana_signed_send_is_provably_absent(" +
		"checked_withdrawal_id uuid, checked_blockchain_id uuid) RETURNS boolean"
)

// prove-reversible cannot see this: its up-one re-applies the migration before the dump.
func TestTheHealthyScannerRollbackRestoresEveryProofVerbatim(t *testing.T) {
	down := migrationBySlug(t, healthyScannerSlug, "down")
	absenceDepth := migrationBySlug(t, absenceDepthSlug, "up")
	for _, tc := range []struct{ installed, signature, end string }{
		{absenceDepth, sweepLegTrigger, "\n$function$;"},
		{absenceDepth, xrplAbsenceProof, "\n$$;"},
		{withdrawalAbsences, solanaAbsenceProof, "\n$$;"},
	} {
		installed := migrationFunction(t, tc.installed, tc.signature, tc.end)
		restored := migrationFunction(t, down, tc.signature, tc.end)
		if installed != restored {
			t.Errorf("the rollback does not restore %s verbatim.\n%s installed:\n%s\n\nthe rollback restores:\n%s",
				tc.signature, tc.installed, installed, restored)
		}
	}
}

// The bodies are copied by hand: each XRPL and Solana proof gains the healthy-checkpoint fence and nothing else.
func TestTheXRPLAndSolanaProofsGainOnlyTheHealthyScannerFence(t *testing.T) {
	health := func(indent int) string {
		pad := strings.Repeat(" ", indent)
		return pad + "AND checkpoint.halted_at IS NULL\n" +
			pad + "AND checkpoint.scanner_stale IS FALSE\n" +
			pad + "AND checkpoint.last_error IS NULL\n"
	}
	const (
		xrplStream        = "                             AND checkpoint.stream = 'live:xrpl:canonical:v1'\n"
		solanaStream      = "                             AND checkpoint.stream = 'live:solana:canonical:v1'\n"
		triggerXRPLStream = "                           AND checkpoint.stream = 'live:xrpl:canonical:v1'\n"
		triggerHeight     = "                       AND (block.metadata->>'block_height') IS NOT NULL\n"
	)
	triggerSolanaFence := triggerHeight +
		"                       AND EXISTS (\n" +
		"                           SELECT 1\n" +
		"                             FROM public.chain_sync_checkpoints AS checkpoint\n" +
		"                            WHERE checkpoint.blockchain_id = OLD.blockchain_id\n" +
		"                              AND checkpoint.stream = 'live:solana:canonical:v1'\n" +
		health(30) +
		"                       )\n"

	up := migrationBySlug(t, healthyScannerSlug, "up")
	absenceDepth := migrationBySlug(t, absenceDepthSlug, "up")
	type edit struct{ old, new string }
	for _, tc := range []struct {
		installed, signature, end string
		edits                     []edit
	}{
		{absenceDepth, xrplAbsenceProof, "\n$$;", []edit{{xrplStream, xrplStream + health(29)}}},
		{withdrawalAbsences, solanaAbsenceProof, "\n$$;", []edit{{solanaStream, solanaStream + health(29)}}},
		{absenceDepth, sweepLegTrigger, "\n$function$;", []edit{
			{triggerXRPLStream, triggerXRPLStream + health(27)},
			{triggerHeight, triggerSolanaFence},
		}},
	} {
		want := migrationFunction(t, tc.installed, tc.signature, tc.end)
		for _, e := range tc.edits {
			if strings.Count(want, e.old) != 1 {
				t.Fatalf("%s: %s no longer holds exactly one %q", tc.signature, tc.installed, e.old)
			}
			want = strings.Replace(want, e.old, e.new, 1)
		}
		if got := migrationFunction(t, up, tc.signature, tc.end); got != want {
			t.Errorf("%s is not %s's with only the healthy-checkpoint fence added:\n%s", tc.signature, tc.installed, got)
		}
	}
}
