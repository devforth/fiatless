package depositrecon

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

// confirmedMovementsAt as deposit_gap_outflows (migration 161) follows it: a change to it must reach the view too.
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

// The console's outflow view names the spend the credit door refuses by: its LedgerCounts verbatim, and each condition
// of the confirmed movements it reads, each step by key. A change to either fragment needs a migration of the view.
func TestTheGapOutflowViewReadsTheCreditDoorsUncountedSpend(t *testing.T) {
	const view = "VIEW public.deposit_gap_outflows AS"
	ups, err := filepath.Glob(filepath.Join(testutil.MigrationsDir(t), "*.up.sql"))
	if err != nil {
		t.Fatal(err)
	}
	version := func(path string) int {
		number, _ := strconv.Atoi(strings.SplitN(filepath.Base(path), "_", 2)[0])
		return number
	}
	slices.SortFunc(ups, func(a, b string) int { return version(a) - version(b) })
	newest := ""
	for _, up := range ups {
		text, err := os.ReadFile(up)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(text), view) {
			newest = string(text)
		}
	}
	if newest == "" {
		t.Fatal("no migration defines public.deposit_gap_outflows")
	}
	flat := func(sql string) string { return strings.Join(strings.Fields(sql), " ") }
	if flat(confirmedMovementsAt) != flat(outflowViewFollows) {
		t.Fatal("confirmedMovementsAt changed: follow it in deposit_gap_outflows with a migration, then here")
	}
	definition := flat(newest)
	uncounted := flat("WHERE movement.amount < 0 AND movement.before_floor IS NOT TRUE AND NOT " + LedgerCounts)
	if !strings.Contains(flat(LedgerAtGapSQL), uncounted) {
		t.Fatal("premise: LedgerAtGapSQL no longer finds its uncounted spend this way; follow it in the view")
	}
	for _, rule := range []string{
		uncounted,
		"transaction.id AS chain_transaction_id, transaction.blockchain_id, " +
			"event.block_position < holder.history_floor_position AS before_floor",
		"WHERE effect.chain_asset_id = reading.chain_asset_id AND effect.address = CASE WHEN runtime.namespace = " +
			"'eip155' THEN lower(holder.address) ELSE holder.address END",
		"JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = holder.blockchain_id",
		"WHERE event.id = effect.event_id",
		"WHERE transaction.id = event.chain_transaction_id",
		"WHERE holder.id = reading.deposit_wallet_id AND effect.blockchain_id = holder.blockchain_id " +
			"AND effect.kind IN ('balance_delta', 'fee') AND event.blockchain_id = effect.blockchain_id " +
			"AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized') " +
			"AND transaction.blockchain_id = event.blockchain_id AND transaction.state = 'confirmed' " +
			"AND event.block_position <= reading.to_position",
	} {
		if !strings.Contains(definition, flat(rule)) {
			t.Errorf("deposit_gap_outflows does not read the credit door's uncounted spend:\nwant inside the view:\n%s",
				flat(rule))
		}
	}
}
