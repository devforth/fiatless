package schemaupgrade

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
	"solana_transaction_intents.solana_transaction_intents_source_token_account_check.source_token_account": "" +
		"same asset-shape constraint requires it IS NOT NULL on the SPL arm",
	"solana_transaction_intents.solana_transaction_intents_destination_token_account_check.destination_token_account": "" +
		"same asset-shape constraint requires it IS NOT NULL on the SPL arm",
	"evm_sweep_nonce_allocations.ck_evm_sweep_nonce_allocations_nonce.nonce": "" +
		"ck_evm_sweep_nonce_allocations_nonce_by_shape requires nonce IS NOT NULL for an " +
		"EVM-shaped address and IS NULL for every other family",

	// Latent: real holes, but only under phase modes, and only mode 'count' is provisioned.
	// Whoever provisions a phase mode must fix these first.
	"confirmation_policies.ck_confirmation_policies_configuration.target_phase": "" +
		"LATENT: only mode 'count' is provisioned, and the count arm requires target_phase IS NULL",
	"chain_transactions.ck_chain_transactions_confirmation_state.target_phase": "" +
		"LATENT: phase columns are unused under mode 'count'",
	"chain_transactions.ck_chain_transactions_confirmation_state.current_phase": "" +
		"LATENT: phase columns are unused under mode 'count'",
	"chain_transactions.ck_chain_transactions_confirmation_state.current_confirmation_count": "" +
		"LATENT: the count arm requires current_confirmation_count IS NOT NULL; only the " +
		"non-count arm leaves it open",
	"chain_transactions.ck_chain_transactions_snapshot.target_phase": "" +
		"LATENT: phase columns are unused under mode 'count'",
	"chain_transactions.ck_chain_transactions_calculation_shape.required_position": "" +
		"LATENT: the count arm pairs required_position with inclusion_position explicitly; " +
		"the non-count arm is the open one",
}

func TestNoCheckAdmitsARowByEvaluatingToNull(t *testing.T) {
	t.Cleanup(startPostgres(t))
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
