package server

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"fiatless/internal/outbound"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
)

// What a lane writes when it hands a claim back because the fee it may sign is short.
func (n *moneyNetwork) overTheFeeLimit(t *testing.T, payout uuid.UUID) {
	t.Helper()
	mustSeed(t, n.db, `UPDATE withdrawals SET last_error = ?, last_error_at = now() WHERE id = ?`,
		outbound.FeeAboveLimitCode, payout)
}

// A payout waiting on its fee limit counts queued and mid-claim; one whose claim signed, sent or not, does not.
func TestTheFeeLimitGaugeCountsPayoutsWaitingOnTheirFee(t *testing.T) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	defer cleanup()

	db, n := evmMoneyNetwork(t)
	series := fmt.Sprintf(`fiatless_withdrawals_over_the_fee_limit{network_id="%s"}`, n.blockchainID)
	requireNoGauge(t, renderAsRuntime(t, db, nil), series)

	n.overTheFeeLimit(t, n.payout(t, "queued", time.Hour, 0, ""))
	claim := func() uuid.UUID {
		claimed := n.payout(t, "queued", time.Hour, 0, "")
		n.overTheFeeLimit(t, claimed)
		mustSeed(t, db, `
			UPDATE withdrawals
			   SET status = 'signing', attempt_count = 1, next_attempt_at = NULL, last_attempt_at = now(),
			       lease_owner = 'money-test', lease_acquired_at = now(),
			       lease_expires_at = now() + interval '2 minutes', lease_fencing_token = lease_fencing_token + 1,
			       updated_at = now()
			 WHERE id = ?`, claimed)
		return claimed
	}
	claim()
	// Its send went unanswered: it waits in signing on its signed bytes, not on its fee.
	n.signedIntent(t, claim(), n.hash())
	n.overTheFeeLimit(t, n.payout(t, "broadcast", time.Hour, time.Minute, n.hash()))
	mustSeed(t, db, `UPDATE withdrawals SET last_error = 'rpc_estimate_failed', last_error_at = now() WHERE id = ?`,
		n.payout(t, "queued", time.Hour, 0, ""))
	requireGauge(t, renderAsRuntime(t, db, nil), series, 2, 0)

	// A held token's one row counts its queued payouts, which wait unwritten; its lapsed row counts none.
	held := n.payout(t, "queued", time.Hour, 0, "")
	mustSeed(t, db, `INSERT INTO outbound_fee_limit_holds (blockchain_id, chain_asset_id, withdrawal_id, held_until)
		VALUES (?, ?, ?, now() + interval '10 minutes')`, n.blockchainID, n.assetID, held)
	requireGauge(t, renderAsRuntime(t, db, nil), series, 4, 0)
	// As the lane reads it: a row whose own payout was sent holds nothing, though it has not lapsed.
	mustSeed(t, db, `UPDATE outbound_fee_limit_holds SET withdrawal_id = ?`,
		n.payout(t, "broadcast", time.Hour, time.Minute, n.hash()))
	requireGauge(t, renderAsRuntime(t, db, nil), series, 2, 0)
	mustSeed(t, db, `UPDATE outbound_fee_limit_holds SET withdrawal_id = ?`, held)
	requireGauge(t, renderAsRuntime(t, db, nil), series, 4, 0)
	mustSeed(t, db, `UPDATE outbound_fee_limit_holds SET held_until = now() - interval '1 second'`)
	requireGauge(t, renderAsRuntime(t, db, nil), series, 2, 0)
}

// Every scrape runs it: finished payouts only grow, so the planner's own choice must leave them unread.
func TestTheFeeLimitGaugeReadsOnlyLivePayouts(t *testing.T) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	defer cleanup()

	const finished, readBudget = 2000, 100
	db, n := evmMoneyNetwork(t)
	n.history(t, finished)
	n.overTheFeeLimit(t, n.payout(t, "queued", time.Hour, 0, ""))
	for _, statistics := range []string{"absent", "fresh"} {
		if statistics == "fresh" {
			mustSeed(t, db, `ANALYZE withdrawals`)
		}
		var plan string
		if err := db.Raw(`EXPLAIN (ANALYZE, FORMAT JSON) ` + withdrawalsOverTheFeeLimitSQL).Row().Scan(&plan); err != nil {
			t.Fatalf("explain the gauge: %v", err)
		}
		var nodes []map[string]any
		if err := json.Unmarshal([]byte(plan), &nodes); err != nil {
			t.Fatal(err)
		}
		read := 0.0
		walkPlan(nodes[0]["Plan"].(map[string]any), "", func(node map[string]any, relation string) {
			if relation != "withdrawals" || node["Relation Name"] == nil {
				return
			}
			loops, _ := node["Actual Loops"].(float64)
			for _, key := range []string{"Actual Rows", "Rows Removed by Filter", "Rows Removed by Index Recheck"} {
				rows, _ := node[key].(float64)
				read += rows * loops
			}
		})
		if read < 1 || read > readBudget {
			t.Fatalf("with %s statistics the gauge read %.0f payouts beside %d finished ones, want only the live:\n%s",
				statistics, read, finished, plan)
		}
	}
}
