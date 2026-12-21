package testutil

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
)

// Triggers that keep the custody totals: a test that turns a table's guards off keeps these on.
var totalsTriggers = []string{
	"chain_effects_count_address_balances", "chain_effects_uncount_address_balances",
	"chain_effects_move_address_balance", "chain_events_count_address_balances",
	"ledger_postings_treasury_balance", "deposit_gap_incidents_uncount_treasury",
	"chain_signer_bindings_recount_treasury", "chain_signer_bindings_recount_moved_treasury",
	"chain_runtime_identities_recount_treasury", "chain_runtime_identities_recount_moved_treasury",
	"chain_effects_owe_deposit_credits", "chain_effects_owe_changed_deposit_credits",
	"chain_effects_forget_deposit_credits", "chain_events_owe_deposit_credits",
	"chain_transactions_owe_deposit_credits", "deposit_wallets_owe_deposit_credits",
	"deposit_wallets_owe_relinked_deposit_credits", "chain_sweep_policies_owe_deposit_credits",
	"chain_sweep_policies_owe_moved_deposit_credits", "withdrawals_settle_deposit_credits",
	"sweep_verdicts_settle_deposit_credits",
	// The kept movements and landings.
	"chain_effects_count_wallet_movements", "chain_effects_recount_deleted_wallet_movements",
	"chain_effects_recount_moved_wallet_movement", "chain_events_recount_wallet_movements",
	"wallets_count_wallet_movements", "wallets_forget_wallet_movements", "wallets_recount_moved_wallet_movements",
	"wallet_meta_recount_wallet_movements",
	"chain_runtime_identities_recount_wallet_movements", "chain_runtime_identities_recount_moved_wallet_movements",
	// Each wallet's kept last activity.
	"wallet_movements_recount_wallet_activity", "wallet_movements_recount_changed_wallet_activity",
	"wallet_movements_recount_deleted_wallet_activity", "chain_transactions_recount_wallet_activity",
	"chain_transactions_queue_landings", "chain_transactions_requeue_landings", "chain_transactions_forget_landings",
	"signed_transaction_intents_queue_landings", "bitcoin_sweep_intents_queue_landings",
	"ledger_postings_settle_landings", "bitcoin_sweep_transaction_links_settle_landings",
	"ledger_chain_transaction_roles_settle_landings",
	// The pending payments' kept own-spend verdicts.
	"chain_effects_forget_pending_own_spends", "chain_effects_forget_deleted_pending_own_spends",
	"chain_effects_forget_moved_pending_own_spends", "chain_events_forget_pending_own_spends",
	"chain_transactions_forget_pending_own_spends", "wallets_forget_pending_own_spends",
	"wallets_forget_deleted_pending_own_spends", "wallets_forget_moved_pending_own_spends",
	"wallet_meta_forget_pending_own_spends", "chain_runtime_identities_forget_pending_own_spends",
}

// Every table the checks below read, the kept totals first.
var custodyTotalsTables = []string{
	"chain_address_balances", "treasury_posted_balances", "unswept_deposit_credits", "chain_effects", "chain_events",
	"chain_transactions", "ledger_postings", "deposit_gap_incidents", "chain_signer_bindings",
	"chain_runtime_identities", "deposit_wallets", "chain_sweep_policies", "withdrawals", "sweep_verdicts",
}

// The alert page's custody checks, each with the tables (or table.column) it reads: one a test renamed or never
// migrated skips only it.
var keptRowChecks = []struct {
	marker string
	tables []string
}{
	{"-- Payout landings the kept list", []string{"unsettled_payout_landings", "signed_transaction_intents",
		"withdrawals.kind", "chain_transactions", "ledger_postings"}},
	{"-- Consolidation landings the kept list", []string{"unlinked_sweep_landings", "bitcoin_sweep_intents",
		"bitcoin_sweep_transaction_links", "signed_transaction_intents", "withdrawals.kind",
		"ledger_chain_transaction_roles", "chain_transactions"}},
	{"-- Movements whose kept row", []string{"wallet_movements", "wallets", "wallet_meta", "chain_runtime_identities",
		"chain_effects", "chain_events", "chain_transactions"}},
	{"-- Wallets whose kept last activity", []string{"wallet_activity", "wallet_movements", "chain_transactions",
		"wallets", "wallet_meta"}},
	{"-- Pending payments whose kept own-spend verdicts", []string{"pending_own_spend_verdicts", "chain_transactions",
		"chain_events", "chain_effects", "wallets", "wallet_meta", "chain_runtime_identities"}},
}

func tablesPresent(ctx context.Context, db *gorm.DB, tables []string) (bool, error) {
	var present bool
	err := db.WithContext(ctx).Raw(`
		SELECT bool_and(CASE WHEN strpos(name, '.') = 0 THEN to_regclass('public.' || name) IS NOT NULL
		                     ELSE EXISTS (SELECT 1 FROM pg_attribute
		                                   WHERE attrelid = to_regclass('public.' || split_part(name, '.', 1))
		                                     AND attname = split_part(name, '.', 2) AND NOT attisdropped) END)
		  FROM unnest(?::text[]) AS name`,
		"{"+strings.Join(tables, ",")+"}").Scan(&present).Error
	return present, err
}

// EnableTotalsTriggers turns the totals' and kept rows' triggers back on after a table's user triggers were turned off.
func EnableTotalsTriggers(tx *gorm.DB, table string) error {
	var present []string
	if err := tx.Raw(`
		SELECT tgname FROM pg_trigger WHERE tgrelid = to_regclass(?) AND NOT tgisinternal AND tgname = ANY (?)`,
		"public."+table, "{"+strings.Join(totalsTriggers, ",")+"}").Scan(&present).Error; err != nil {
		return err
	}
	for _, trigger := range present {
		if err := tx.Exec(`ALTER TABLE ` + table + ` ENABLE TRIGGER ` + trigger).Error; err != nil {
			return err
		}
	}
	return nil
}

// The runbook's check of the kept totals that starts at marker, as the docs site's Lanes alert page prints it.
func custodyTotalsCheck(marker string) (string, error) {
	backend, err := backendDir()
	if err != nil {
		return "", err
	}
	runbook, err := os.ReadFile(filepath.Join(backend, "..", "frontend", "docs-site", "operate", "alerts", "lanes.md"))
	if err != nil {
		return "", err
	}
	start := strings.Index(string(runbook), marker)
	block, _, found := strings.Cut(string(runbook)[max(start, 0):], "```")
	if start < 0 || !found {
		return "", fmt.Errorf("the runbook has no SQL block starting %q", marker)
	}
	return block, nil
}

// The credits the /metrics unswept gauge owed, read from the week's history.
const owedFromHistory = `
SELECT credit.id
  FROM chain_effects AS credit
  -- A row switched off owes nothing.
  JOIN chain_sweep_policies AS policy ON policy.chain_asset_id = credit.chain_asset_id
   AND to_jsonb(policy) ->> 'enabled' IS DISTINCT FROM 'false'
  JOIN deposit_wallets AS deposit ON deposit.wallet_id = credit.wallet_id
  JOIN chain_events AS event ON event.id = credit.event_id AND event.blockchain_id = credit.blockchain_id
  JOIN chain_transactions AS chain_tx ON chain_tx.id = event.chain_transaction_id
  CROSS JOIN LATERAL (
      SELECT GREATEST(
             (SELECT max(sweep.created_at) FROM withdrawals AS sweep
               WHERE sweep.source_wallet_id = deposit.id AND sweep.chain_asset_id = credit.chain_asset_id
                 AND sweep.kind = 'sweep' AND sweep.status = 'confirmed'),
             (SELECT max(answer.decided_at) FROM sweep_verdicts AS answer
               WHERE answer.deposit_wallet_id = deposit.id AND answer.chain_asset_id = credit.chain_asset_id
                 AND answer.verdict IN ('zero_balance', 'below_threshold'))) AS at) AS verdict
 WHERE credit.created_at > now() - interval '7 days'
   AND credit.wallet_id IS NOT NULL AND credit.kind = 'balance_delta' AND credit.amount > 0
   AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
   AND chain_tx.blockchain_id = event.blockchain_id AND chain_tx.state = 'confirmed'
   AND (verdict.at IS NULL OR verdict.at <= chain_tx.confirmed_at)`

// Runs after every DB test: every address's and treasury's kept total is the sum of its history (the runbook's checks),
// and every credit the unswept gauge owed from history is one it reads. A credit a sweep's planning could not see while
// its confirmation was still writing may stay owed after that sweep's verdict, so only that direction is exact.
// The kept landings, movements and last activities are each exactly their history.
func CheckCustodyTotals(tb testing.TB, db *gorm.DB) {
	tb.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	for _, check := range keptRowChecks {
		present, err := tablesPresent(ctx, db, check.tables)
		if err != nil {
			tb.Errorf("kept rows check: %v", err)
			return
		}
		if !present {
			continue
		}
		query, err := custodyTotalsCheck(check.marker)
		if err != nil {
			tb.Errorf("kept rows check: %v", err)
			return
		}
		var drifted []map[string]any
		if err := db.WithContext(ctx).Raw(query).Scan(&drifted).Error; err != nil {
			tb.Errorf("kept rows check %q: %v", check.marker, err)
			return
		}
		for _, row := range drifted {
			tb.Errorf("a kept row is not its history (%s): %v", strings.TrimPrefix(check.marker, "-- "), row)
		}
	}
	// A database migrated short of 138, or one a test renamed a table of, holds nothing these checks can read.
	present, err := tablesPresent(ctx, db, custodyTotalsTables)
	if err != nil {
		tb.Errorf("custody totals check: %v", err)
		return
	}
	if !present {
		return
	}
	for _, marker := range []string{"-- Addresses whose kept custody", "-- Treasuries whose kept count"} {
		check, err := custodyTotalsCheck(marker)
		if err != nil {
			tb.Errorf("custody totals check: %v", err)
			return
		}
		var drifted []map[string]any
		if err := db.WithContext(ctx).Raw(check).Scan(&drifted).Error; err != nil {
			tb.Errorf("custody totals check %q: %v", marker, err)
			return
		}
		for _, row := range drifted {
			tb.Errorf("a kept total is not the sum of its history (%s): %v", strings.TrimPrefix(marker, "-- "), row)
		}
	}
	var missed []string
	if err := db.WithContext(ctx).Raw(`
		SELECT owed.id::text FROM (` + owedFromHistory + `) AS owed
		 WHERE NOT EXISTS (SELECT 1 FROM unswept_deposit_credits AS kept WHERE kept.chain_effect_id = owed.id)
		 ORDER BY 1`).Scan(&missed).Error; err != nil {
		tb.Errorf("unswept credit check: %v", err)
		return
	}
	for _, credit := range missed {
		tb.Errorf("credit %s is owed a sweep by its history, but unswept_deposit_credits does not hold it", credit)
	}
}
