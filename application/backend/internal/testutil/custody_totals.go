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

// Triggers that keep migration 138's totals: a test that turns a table's guards off keeps these on.
var totalsTriggers = []string{
	"chain_effects_count_address_balances", "chain_effects_uncount_address_balances",
	"chain_effects_move_address_balance", "chain_events_count_address_balances",
	"project_asset_postings_treasury_balance", "deposit_gap_incidents_uncount_treasury",
	"wallet_meta_recount_treasury", "wallet_meta_recount_moved_treasury",
	"chain_runtime_identities_recount_treasury", "chain_runtime_identities_recount_moved_treasury",
	"chain_effects_owe_deposit_credits", "chain_effects_owe_changed_deposit_credits",
	"chain_effects_forget_deposit_credits", "chain_events_owe_deposit_credits",
	"chain_transactions_owe_deposit_credits", "deposit_wallets_owe_deposit_credits",
	"deposit_wallets_owe_relinked_deposit_credits", "evm_sweep_items_settle_deposit_credits",
	"evm_sweep_items_settle_changed_deposit_credits", "evm_sweep_leg_executions_settle_deposit_credits",
	"evm_sweep_leg_executions_settle_changed_deposit_credits", "chain_sweep_policies_owe_deposit_credits",
	"chain_sweep_policies_owe_moved_deposit_credits",
}

// Every table the checks below read, the kept totals first.
var custodyTotalsTables = []string{
	"chain_address_balances", "treasury_posted_balances", "unswept_deposit_credits", "chain_effects", "chain_events",
	"chain_transactions", "project_asset_postings", "deposit_gap_incidents", "wallet_meta", "chain_runtime_identities",
	"deposit_wallets", "chain_sweep_policies", "evm_sweep_items", "evm_sweep_leg_executions",
}

func enableTotalsTriggers(tx *gorm.DB, table string) error {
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

// The runbook's check of migration 138's totals that starts at marker, as lane-backlog-alerts.md prints it.
func custodyTotalsCheck(marker string) (string, error) {
	backend, err := backendDir()
	if err != nil {
		return "", err
	}
	runbook, err := os.ReadFile(filepath.Join(backend, "..", "..", "docs", "runbooks", "lane-backlog-alerts.md"))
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

// The credits the /metrics unswept gauge owed before migration 138, read from the week's history.
const owedFromHistory = `
SELECT credit.id
  FROM chain_effects AS credit
  JOIN chain_sweep_policies AS policy ON policy.chain_asset_id = credit.chain_asset_id
  JOIN deposit_wallets AS deposit ON deposit.wallet_id = credit.wallet_id
  JOIN chain_events AS event ON event.id = credit.event_id AND event.blockchain_id = credit.blockchain_id
  JOIN chain_transactions AS chain_tx ON chain_tx.id = event.chain_transaction_id
  CROSS JOIN LATERAL (
      SELECT max(item.created_at) AS at
        FROM evm_sweep_items AS item
       WHERE item.deposit_wallet_id = deposit.id AND item.chain_asset_id = credit.chain_asset_id
         AND (item.status = 'settled' AND NOT EXISTS (
                  SELECT 1 FROM evm_sweep_leg_executions AS failed
                   WHERE failed.evm_sweep_item_id = item.id AND failed.attention_reason_code = 'protocol_execution_failed')
              OR item.skip_reason_code IN ('zero_balance', 'below_threshold'))) AS verdict
 WHERE credit.created_at > now() - interval '7 days'
   AND credit.wallet_id IS NOT NULL AND credit.kind = 'balance_delta' AND credit.amount > 0
   AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
   AND chain_tx.blockchain_id = event.blockchain_id AND chain_tx.state = 'confirmed'
   AND (verdict.at IS NULL OR verdict.at <= chain_tx.confirmed_at)`

// Runs after every DB test: every address's and treasury's kept total is the sum of its history (the runbook's checks),
// and every credit the unswept gauge owed from history is one it reads. A credit a sweep's planning could not see while
// its confirmation was still writing may stay owed after that sweep's verdict, so only that direction is exact.
func CheckCustodyTotals(tb testing.TB, db *gorm.DB) {
	tb.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	// A database migrated short of 138, or one a test renamed a table of, holds nothing these checks can read.
	var present bool
	if err := db.WithContext(ctx).Raw(`
		SELECT bool_and(to_regclass('public.' || name) IS NOT NULL) FROM unnest(?::text[]) AS name`,
		"{"+strings.Join(custodyTotalsTables, ",")+"}").Scan(&present).Error; err != nil {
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
