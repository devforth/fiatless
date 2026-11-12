package schemaupgrade

import (
	"strings"
	"testing"

	"fiatless/internal/sqlfrag"
	"fiatless/internal/testutil"
)

const scannerRuleSlug = "_a_balance_reads_the_scanner_as_the_payout_guard_does"

// prove-reversible cannot see this: its up-one re-applies the guard before the dump.
func TestTheScannerRuleRollbackRestoresTheReservationGuard(t *testing.T) {
	requireTheRollbackRestores(t, scannerRuleSlug, "enforce_healthy_canonical_checkpoint_for_reservation")
	down := migrationText(t, migrationBySlug(t, scannerRuleSlug, "down"))
	if !strings.Contains(down, "\nDROP FUNCTION public.canonical_checkpoint_admits_spend(uuid, bigint);\n") {
		t.Error("the rollback leaves the shared scanner rule behind")
	}
}

// The rule moved, not changed: every clause of the guard's healthy-checkpoint test is in the shared function.
func TestTheSharedScannerRuleKeepsEveryClauseOfTheGuard(t *testing.T) {
	up := migrationBySlug(t, scannerRuleSlug, "up")
	guard, _ := definitionBefore(t, up, functionDefinition, "enforce_healthy_canonical_checkpoint_for_reservation")
	rule := functionDefinition(t, migrationText(t, up), "canonical_checkpoint_admits_spend")
	clauses := 0
	for _, line := range strings.Split(guard, "\n") {
		clause := strings.TrimSuffix(strings.TrimSpace(line), ";")
		if !strings.HasPrefix(clause, "AND ") || !strings.Contains(clause, "checkpoint") {
			continue
		}
		clauses++
		if !strings.Contains(rule, clause) {
			t.Errorf("the shared scanner rule drops the guard's clause %q", clause)
		}
	}
	if clauses != 16 {
		t.Fatalf("read %d checkpoint clauses of the guard, want its 16", clauses)
	}
}

// The lanes' pre-gates spell the live rule's health test as sqlfrag.HealthyCheckpoint: the two hold the same clauses.
func TestTheLanesHealthyCheckpointIsTheLiveRulesHealthTest(t *testing.T) {
	t.Cleanup(startPostgres(t))
	db := testutil.NewPostgresDB(t)
	var rule string
	if err := db.Raw(`SELECT prosrc FROM pg_proc WHERE proname = 'canonical_checkpoint_admits_spend'`).
		Scan(&rule).Error; err != nil || rule == "" {
		t.Fatalf("read the live rule: %q, %v", rule, err)
	}
	clauses := func(text string) map[string]bool {
		found := map[string]bool{}
		for _, line := range strings.Split(text, "\n") {
			clause := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(line), "AND "), ")")
			// The network, its lane and the payout's revision are the rule's own, not the health test's.
			if strings.Contains(clause, "checkpoint.") && !strings.Contains(clause, "typed_checkpoint") &&
				!strings.Contains(clause, "checkpoint.blockchain_id =") && !strings.Contains(clause, "checkpoint.stream") &&
				!strings.Contains(clause, "allowlist_revision") {
				found[clause] = true
			}
		}
		return found
	}
	live, lanes := clauses(rule), clauses(sqlfrag.HealthyCheckpoint)
	for clause := range live {
		if !lanes[clause] {
			t.Errorf("the live rule tests %q and sqlfrag.HealthyCheckpoint does not", clause)
		}
	}
	for clause := range lanes {
		if !live[clause] {
			t.Errorf("sqlfrag.HealthyCheckpoint tests %q and the live rule does not", clause)
		}
	}
	if len(live) != 12 {
		t.Fatalf("read %d health clauses of the live rule, want 12", len(live))
	}
}
