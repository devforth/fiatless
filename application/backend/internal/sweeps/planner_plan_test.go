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

// As a plan, whatever the statistics: a pass reads a wallet's effects by the wallet and each effect's event and
// transaction by its key alone. With nested loops priced out, a flattened join would scan or hash a table instead.
func TestAPassReadsEachEffectsEventAndTransactionByKey(t *testing.T) {
	t.Parallel()
	f := newPlannerFixture(t, evmPlannerSeed())
	wallet, _ := f.wallet(t)
	f.credit(t, wallet, f.native, "2")
	planner := f.planner(t, f.evmFamily(newPlannerEVMNode(f.seed.treasury)))
	network := plannedNetwork{ID: f.network, profile: mustProfile(t, f.seed.namespace)}
	byID := regexp.MustCompile(`^\(id = \w+\.(event_id|chain_transaction_id)\)$`)
	byKey := map[string]*regexp.Regexp{"chain_events": byID, "chain_transactions": byID,
		"chain_effects": regexp.MustCompile(`^\(\(wallet_id = \w+\.wallet_id\) AND `)}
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
			if key := byKey[node.Relation]; key != nil && !slices.Contains(reorg, node.Alias) {
				if node.Type != "Index Scan" && node.Type != "Index Only Scan" || !key.MatchString(node.Cond) {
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
		// The verdict's news and the balance each read all three, the news the newest effect besides, and an open hold its
		// payment.
		if reads["chain_effects"] < 3 || reads["chain_events"] != 2 || reads["chain_transactions"] != 3 {
			t.Fatalf("the pass (manual %t) reads effects, events and transactions %v times, want at least 3, 2 and 3", manual, reads)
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
