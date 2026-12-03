package guards

import (
	"sort"
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

// A CHECK admits a row when it evaluates to NULL, and comparing a NULL column yields NULL. Each entry
// is a nullable column compared with no arm requiring it, with the reason it is safe or latent.
var nullHoleExemptions = map[string]string{
	// Safe: a shape constraint on the same table decides presence; the column CHECK only decides format.
	"solana_transaction_intents.solana_transaction_intents_token_mint_check.token_mint": "" +
		"ck_solana_transaction_intents_asset_shape requires token_mint IS NOT NULL on the " +
		"SPL arm and IS NULL on the native arm",

	// Latent: a transaction in a block with no required position passes. The canonical writer and the confirmation
	// worker write both together, and a reverted one clears both; requiring it waits for every fixture to say it.
	"chain_transactions.ck_chain_transactions_calculation_shape.required_position": "" +
		"LATENT: every writer sets required_position with inclusion_position",
}

func TestNoCheckAdmitsARowByEvaluatingToNull(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	var found []string
	if err := db.Raw(`
		SELECT DISTINCT c.conrelid::regclass || '.' || c.conname || '.' || a.attname
		  FROM pg_constraint AS c
		  JOIN unnest(c.conkey) AS k(attnum) ON true
		  JOIN pg_attribute AS a ON a.attrelid = c.conrelid AND a.attnum = k.attnum
		 WHERE c.contype = 'c'
		   AND NOT a.attnotnull
		   -- compared, in either spelling the planner emits: col ~ ... or (col)::text ~ ...
		   AND pg_get_constraintdef(c.oid) ~ ('\(?' || a.attname || '\)?(::[a-z ]+)? (~|=) ')
		   -- and no arm anywhere requires it to be present
		   AND pg_get_constraintdef(c.oid) !~ (a.attname || '\)?(::[a-z ]+)? IS NOT NULL')
		   -- excluding the deliberate optional-field idiom, (col IS NULL) OR (col ~ ...)
		   AND pg_get_constraintdef(c.oid) !~ ('\(?' || a.attname || '\)?(::[a-z ]+)? IS NULL\) OR')
		 ORDER BY 1
	`).Scan(&found).Error; err != nil {
		t.Fatalf("scan constraints: %v", err)
	}

	seen := make(map[string]bool, len(found))
	for _, entry := range found {
		seen[entry] = true
		reason, exempt := nullHoleExemptions[entry]
		if !exempt {
			t.Errorf("%s compares a nullable column that no arm requires, so the CHECK "+
				"evaluates to NULL when it is absent and the row is ADMITTED. Either require "+
				"the column (see migration 21) or add it to nullHoleExemptions with the "+
				"companion constraint that makes it safe.", entry)
			continue
		}
		if strings.TrimSpace(reason) == "" {
			t.Errorf("%s is exempt with no reason recorded", entry)
		}
	}

	var stale []string
	for entry := range nullHoleExemptions {
		if !seen[entry] {
			stale = append(stale, entry)
		}
	}
	sort.Strings(stale)
	for _, entry := range stale {
		t.Errorf("%s is listed as a known NULL hole but the catalog no longer has that shape "+
			"-- if it was fixed, delete the entry; if the constraint was renamed or dropped, "+
			"say so here", entry)
	}
}
