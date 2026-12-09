package schemaupgrade

import (
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The lanes' pre-gates spell the live rule's health test as sqlfrag.HealthyCheckpoint: the two hold the same clauses.
func TestTheLanesHealthyCheckpointIsTheLiveRulesHealthTest(t *testing.T) {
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
			// The network and its lane are the rule's own, not the health test's.
			if strings.Contains(clause, "checkpoint.") && !strings.Contains(clause, "typed_checkpoint") &&
				!strings.Contains(clause, "checkpoint.blockchain_id =") && !strings.Contains(clause, "checkpoint.stream") {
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
