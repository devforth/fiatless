package sweeps

import (
	"encoding/json"
	"regexp"
	"slices"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// As a plan, whatever the statistics: a pass reads each effect's event and transaction by its key alone. With
// nested loops priced out, a flattened join would scan or hash either table instead.
func TestAPassReadsEachEffectsEventAndTransactionByKey(t *testing.T) {
	t.Parallel()
	f := newPlannerFixture(t, evmPlannerSeed())
	wallet, _ := f.wallet(t)
	f.credit(t, wallet, f.native, "2")
	planner := f.planner(t, f.evmFamily(newPlannerEVMNode(f.seed.treasury)))
	network := plannedNetwork{ID: f.network, profile: mustProfile(t, f.seed.namespace)}
	byKey := regexp.MustCompile(`^\(id = \w+\.(event_id|chain_transaction_id)\)$`)
	// addressInFlight's own reads: the network's few unconfirmed transactions, once a pass and never per effect.
	reorg := []string{"taken", "taken_1", "settled_on", "nearest"}
	for _, manual := range []bool{false, true} {
		query, args := planner.enrolQuery(network, plannedAsset{ID: f.native}, plannedBlock{Position: 1}, uuid.Nil,
			manual)
		var plan string
		if err := f.db.Transaction(func(tx *gorm.DB) error {
			testutil.MustExec(t, tx, `SET LOCAL enable_nestloop = off`)
			return tx.Raw(`EXPLAIN (FORMAT JSON) `+query, args).Row().Scan(&plan)
		}); err != nil {
			t.Fatal(err)
		}
		var explained []struct {
			Plan planNode `json:"Plan"`
		}
		if err := json.Unmarshal([]byte(plan), &explained); err != nil || len(explained) != 1 {
			t.Fatalf("read the plan: %v", err)
		}
		reads := map[string]int{}
		var walk func(node planNode)
		walk = func(node planNode) {
			if (node.Relation == "chain_events" || node.Relation == "chain_transactions") && !slices.Contains(reorg, node.Alias) {
				if node.Type != "Index Scan" && node.Type != "Index Only Scan" || !byKey.MatchString(node.Cond) {
					t.Errorf("the pass (manual %t) reads %s by %s %q, not by its key", manual, node.Relation,
						node.Type, node.Cond)
				}
				reads[node.Relation]++
			}
			for _, child := range node.Plans {
				walk(child)
			}
		}
		walk(explained[0].Plan)
		// The verdict's news and the balance each read both.
		if reads["chain_events"] != 2 || reads["chain_transactions"] != 2 {
			t.Fatalf("the pass (manual %t) reads events and transactions %v times, want twice each", manual, reads)
		}
	}
}

type planNode struct {
	Type     string     `json:"Node Type"`
	Relation string     `json:"Relation Name"`
	Alias    string     `json:"Alias"`
	Cond     string     `json:"Index Cond"`
	Plans    []planNode `json:"Plans"`
}
