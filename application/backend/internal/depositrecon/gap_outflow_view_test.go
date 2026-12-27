package depositrecon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// confirmedMovementsAt as deposit_gap_outflows follows it: a change to it must reach the view too.
const outflowViewFollows = `
	SELECT effect.id, effect.amount, effect.wallet_id, effect.address, transaction.id AS chain_transaction_id,
	       transaction.blockchain_id, event.block_position < holder.history_floor_position AS before_floor
	  FROM deposit_wallets AS holder
	  JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = holder.blockchain_id
	  JOIN chain_effects AS effect
	    ON effect.blockchain_id = holder.blockchain_id AND effect.chain_asset_id = reading.chain_asset_id
	   AND effect.address = CASE WHEN runtime.namespace = 'eip155' THEN lower(holder.address) ELSE holder.address END
	  JOIN chain_events AS event ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
	  JOIN chain_transactions AS transaction
	    ON transaction.id = event.chain_transaction_id AND transaction.blockchain_id = event.blockchain_id
	 WHERE holder.id = reading.deposit_wallet_id AND effect.kind IN ('balance_delta', 'fee')
	   AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
	   AND transaction.state = 'confirmed' AND event.block_position <= reading.to_position`

// The outflow view names the spend the credit door refuses by and measures what left by what a comparison counts: its
// LedgerCounts verbatim, and each condition of the confirmed movements it reads, each step by key. A change to either
// fragment needs the view's file changed too.
func TestTheGapOutflowViewReadsTheCreditDoorsUncountedSpend(t *testing.T) {
	view, err := os.ReadFile(filepath.Join(testutil.MigrationsDir(t), "definitions", "views", "deposit_gap_outflows.sql"))
	if err != nil {
		t.Fatal(err)
	}
	// The view names every table schema-qualified; Go's fragments run under the session's search_path.
	flat := func(sql string) string {
		return strings.Join(strings.Fields(strings.ReplaceAll(sql, "public.", "")), " ")
	}
	if flat(confirmedMovementsAt) != flat(outflowViewFollows) {
		t.Fatal("confirmedMovementsAt changed: follow it in definitions/views/deposit_gap_outflows.sql, then here")
	}
	definition := flat(string(view))
	const spend = "WHERE movement.amount < 0 AND movement.before_floor IS NOT TRUE AND NOT "
	for _, premise := range []string{spend + LedgerCounts, "sum(movement.amount) FROM (" + confirmedMovementsAt +
		") AS movement WHERE " + LedgerCounts} {
		if !strings.Contains(flat(LedgerAtGapSQL), flat(premise)) {
			t.Fatalf("premise: LedgerAtGapSQL no longer reads %s; follow it in the view", flat(premise))
		}
	}
	for _, rule := range []string{
		LedgerCounts + " AS counted",
		spend + "movement.counted AND movement.block_position <= reading.to_position",
		"SELECT sum(movement.amount) FROM movement WHERE movement.counted AND movement.block_position <= gap.position",
		"transaction.id AS chain_transaction_id, transaction.blockchain_id, " +
			"event.block_position < holder.history_floor_position AS before_floor",
		"WHERE effect.chain_asset_id = reading.chain_asset_id AND effect.address = CASE WHEN runtime.namespace = " +
			"'eip155' THEN lower(holder.address) ELSE holder.address END",
		"JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = holder.blockchain_id",
		"WHERE event.id = effect.event_id",
		"WHERE transaction.id = event.chain_transaction_id",
		"WHERE holder.id = reading.deposit_wallet_id AND effect.blockchain_id = holder.blockchain_id " +
			"AND effect.kind IN ('balance_delta', 'fee') AND event.blockchain_id = effect.blockchain_id " +
			"AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized') " +
			"AND transaction.blockchain_id = event.blockchain_id AND transaction.state = 'confirmed')",
	} {
		if !strings.Contains(definition, flat(rule)) {
			t.Errorf("deposit_gap_outflows does not read the credit door's uncounted spend:\nwant inside the view:\n%s",
				flat(rule))
		}
	}
}
