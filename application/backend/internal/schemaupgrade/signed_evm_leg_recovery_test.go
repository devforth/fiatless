package schemaupgrade

import (
	"path/filepath"
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

const (
	sweepCaseGuard     = "FUNCTION public.protect_evm_sweep_reconciliation_case() RETURNS trigger"
	sweepCaseInsert    = "FUNCTION public.validate_new_evm_sweep_reconciliation_case() RETURNS trigger"
	sweepBroadcastSeal = "FUNCTION public.assert_evm_sweep_broadcast_state_consistency(" +
		"checked_execution_id uuid) RETURNS void"
	sweepCaseAttention = "ck_evm_sweep_reconciliation_attention CHECK "
	sweepCaseIntent    = "ALTER TABLE ONLY public.evm_sweep_reconciliation_cases\n" +
		"    ADD CONSTRAINT uq_evm_sweep_reconciliation_intent UNIQUE (signed_transaction_intent_id);\n"
	sweepCaseTable = "5_consolidation_holds_bitcoin_utxos.up.sql"
)

// Found by name, so a renumbering at merge cannot orphan these tests.
func signedLegRecovery(t *testing.T, direction string) string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(testutil.MigrationsDir(t),
		"*_signed_evm_legs_recover_from_chain_evidence."+direction+".sql"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("the signed EVM leg recovery %s migration: %v %v", direction, matches, err)
	}
	return filepath.Base(matches[0])
}

func checkExpression(t *testing.T, name, constraint string) string {
	t.Helper()
	body := migrationText(t, name)
	start := strings.Index(body, constraint)
	if start < 0 {
		t.Fatalf("%s: no %q", name, constraint)
	}
	line := body[start+len(constraint):]
	return strings.TrimRight(line[:strings.Index(line, "\n")], ",;")
}

func replacedOnce(t *testing.T, text, old, new string) string {
	t.Helper()
	if strings.Count(text, old) != 1 {
		t.Fatalf("expected exactly one %q", old)
	}
	return strings.Replace(text, old, new, 1)
}

// prove-reversible cannot see this: its up-one re-applies the version before the dump.
func TestSignedLegRecoveryRollbackRestoresTheBaselineVerbatim(t *testing.T) {
	down := signedLegRecovery(t, "down")
	for _, signature := range []string{sweepCaseGuard, sweepCaseInsert, sweepBroadcastSeal} {
		installed := migrationFunction(t, baselineFunctions, signature, "\n$$;")
		if restored := migrationFunction(t, down, signature, "\n$$;"); restored != installed {
			t.Errorf("the rollback does not restore %s verbatim:\n%s", signature, restored)
		}
	}
	if installed, restored := checkExpression(t, sweepCaseTable, sweepCaseAttention),
		checkExpression(t, down, sweepCaseAttention); restored != installed {
		t.Errorf("the rollback restores the attention CHECK as\n%s\nwant\n%s", restored, installed)
	}
	body := migrationText(t, down)
	if !strings.Contains(migrationText(t, baselineFunctions), sweepCaseIntent) ||
		!strings.Contains(body, sweepCaseIntent) {
		t.Error("the rollback does not restore the one-case-per-intent constraint verbatim")
	}
	if !strings.Contains(columnDeclaration(t, sweepCaseTable, "evm_sweep_reconciliation_cases",
		"broadcast_attempt_id"), "NOT NULL") ||
		!strings.Contains(body, "ALTER COLUMN broadcast_attempt_id SET NOT NULL;") {
		t.Error("the rollback does not make broadcast_attempt_id required again")
	}
}

// The functions are copied by hand: each may change only as the version says.
func TestSignedLegRecoveryChangesOnlyWhatItSays(t *testing.T) {
	up := signedLegRecovery(t, "up")
	baseline := func(signature string) string {
		return migrationFunction(t, baselineFunctions, signature, "\n$$;")
	}
	restated := func(signature string) string {
		return migrationFunction(t, up, signature, "\n$$;")
	}

	guard := restated(sweepCaseGuard)
	exitStart := strings.Index(guard, "    -- The one way out of operator_attention")
	exitEnd := strings.Index(guard, "may only adopt its exact landed transaction'\n")
	if exitStart < 0 || exitEnd < exitStart {
		t.Fatal("the case guard has no exact-landing exit")
	}
	exitEnd += strings.Index(guard[exitEnd:], "    END IF;\n") + len("    END IF;\n")
	guard = guard[:exitStart] + guard[exitEnd:]
	guard = replacedOnce(t, guard, "    IF OLD.status = 'resolved' AND\n",
		"    IF OLD.status IN ('operator_attention','resolved') AND\n")
	guard = replacedOnce(t, guard,
		"         NEW.status IN ('retry','operator_attention','resolved')) OR\n"+
			"        (OLD.status = 'operator_attention' AND NEW.status = 'resolved')\n",
		"         NEW.status IN ('retry','operator_attention','resolved'))\n")
	if guard != baseline(sweepCaseGuard) {
		t.Errorf("the case guard differs from the baseline beyond its exit:\n%s", guard)
	}

	insert := restated(sweepCaseInsert)
	armStart := strings.Index(insert, "    -- An attention case beside a broadcast leg")
	armEnd := strings.Index(insert, "        RETURN NEW;\n    END IF;\n")
	if armStart < 0 || armEnd < armStart {
		t.Fatal("the case insert guard has no attention arm")
	}
	insert = insert[:armStart] + insert[armEnd+len("        RETURN NEW;\n    END IF;\n"):]
	if insert != baseline(sweepCaseInsert) {
		t.Errorf("the case insert guard differs from the baseline beyond its attention arm:\n%s", insert)
	}

	seal := replacedOnce(t, restated(sweepBroadcastSeal),
		"     WHERE signed_transaction_intent_id = intent_id\n       AND broadcast_attempt_id IS NOT NULL;\n",
		"     WHERE signed_transaction_intent_id = intent_id;\n")
	if seal != baseline(sweepBroadcastSeal) {
		t.Errorf("the broadcast assertion differs from the baseline beyond its attempt filter:\n%s", seal)
	}
}
