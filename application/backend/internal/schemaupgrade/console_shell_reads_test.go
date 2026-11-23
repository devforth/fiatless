package schemaupgrade

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// The console shell's own reads, as its role runs them on a real schema: the sidebar badges and the deposit toasts.
// The TypeScript suite fakes the database, and a badge whose read fails is logged and hidden, so a wrong column or a
// missing grant would read as "nothing waits".

// The console's $n placeholders as gorm's ?, for a read that gorm runs with arguments.
func gormPlaceholders(sql string) string {
	return regexp.MustCompile(`\$\d+`).ReplaceAllString(sql, "?")
}

func badgeCount(t *testing.T, f *liveFixture, name string, args ...any) string {
	t.Helper()
	rows := asConsole(t, f.db, consoleSQL(t, "menuBadges.ts", name), args...)
	if len(rows) != 1 {
		t.Fatalf("%s answered %d rows, want one count", name, len(rows))
	}
	return fmt.Sprint(rows[0]["n"])
}

func TestTheSidebarBadgesCountOnlyWhatWaitsForAPerson(t *testing.T) {
	t.Cleanup(startPostgres(t))
	f := seedLiveFixture(t)
	counts := func() map[string]string {
		return map[string]string{
			"nonce cases":           badgeCount(t, f, "NONCE_CASES_SQL"),
			"open incidents":        badgeCount(t, f, "OPEN_INCIDENTS_COUNT_SQL"),
			"open deposit gaps":     badgeCount(t, f, "OPEN_DEPOSIT_GAPS_SQL"),
			"open arrivals":         badgeCount(t, f, "OPEN_ARRIVALS_SQL"),
			"failed payouts":        badgeCount(t, f, "FAILED_PAYOUTS_SQL"),
			"testnet networks late": badgeCount(t, f, "NETWORKS_BEHIND_SQL", false),
			"mainnet networks late": badgeCount(t, f, "NETWORKS_BEHIND_SQL", true),
		}
	}
	expect := func(when string, want map[string]string) {
		t.Helper()
		if got := counts(); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s: the badges read %v\nwant                %v", when, got, want)
		}
	}
	none := map[string]string{"nonce cases": "0", "open incidents": "0", "open deposit gaps": "0", "open arrivals": "0",
		"failed payouts": "0", "testnet networks late": "0", "mainnet networks late": "0"}
	expect("nothing waits", none)

	// A payout whose nonce another transaction took, beside one waiting for a person for another reason.
	for _, reason := range []string{"nonce_consumed_elsewhere", "broadcast_outcome_unknown"} {
		withdrawal := f.signingWithdrawal(t, "console-badge-test")
		intent := f.signIntent(t, withdrawal, "console-badge-test", tronHash())
		id := uuid.New()
		mustExec(t, f.db, `
			INSERT INTO outbound_reconciliation_cases (
				id, blockchain_id, withdrawal_id, signed_transaction_intent_id, reason_code, created_by
			) VALUES (?, ?, ?, ?, 'broadcast_outcome_unknown', 'console-badge-test')`,
			id, f.blockchainID, withdrawal, intent)
		mustExec(t, f.db, `
			UPDATE outbound_reconciliation_cases
			   SET status = 'operator_attention', next_attempt_at = NULL, attention_reason_code = ?,
			       attention_requested_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE id = ?`, reason, id)
	}
	// An incident that waits, and one a person acknowledged.
	for _, acknowledged := range []bool{false, true} {
		id := uuid.New()
		mustExec(t, f.db, `
			INSERT INTO treasury_incidents (id, blockchain_id, chain_transaction_id, wallet_id, chain_asset_id, amount, kind)
			VALUES (?, ?, ?, ?, ?, -1.5, 'outside_outflow')`,
			id, f.blockchainID, f.recordTransaction(t, f.db, "detected", tronHash()), f.walletID, f.assetID)
		if acknowledged {
			mustExec(t, f.db, `
				UPDATE treasury_incidents SET acknowledged_at = clock_timestamp(), acknowledged_by = 'console-badge-test',
				       acknowledgement_reason = 'the older deployment moved it' WHERE id = ?`, id)
		}
	}
	// A ledger above the chain has no door, so it is not counted; closed, it makes way for a gap that is.
	gap := func(kind, chain, ledger string) uuid.UUID {
		id := uuid.New()
		mustExec(t, f.db, `
			INSERT INTO deposit_gap_incidents (id, blockchain_id, deposit_wallet_id, chain_asset_id, kind, position,
			       chain_balance, ledger_balance, delta)
			VALUES (?, ?, ?, ?, ?, 100, ?::numeric, ?::numeric, ?::numeric - ?::numeric)`,
			id, f.blockchainID, f.depositID, f.assetID, kind, chain, ledger, chain, ledger)
		return id
	}
	above := gap("ledger_above_chain", "1", "3")
	if got := badgeCount(t, f, "OPEN_DEPOSIT_GAPS_SQL"); got != "0" {
		t.Errorf("an open ledger_above_chain is counted as a gap a person can credit: %s", got)
	}
	mustExec(t, f.db, `UPDATE deposit_gap_incidents SET status = 'resolved', closed_at = clock_timestamp() WHERE id = ?`, above)
	gap("deposit_gap", "3", "1")
	// A payout that failed an hour ago, and one that failed two days ago and was touched since.
	failed := func(failedAgo string) {
		id := uuid.New()
		mustExec(t, f.db, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, allowlist_revision, source, amount, raw_amount, destination_type,
				destination_address, fee_policy, status, next_attempt_at, requested_by, created_at, updated_at
			) VALUES (?, ?, ?, 1, 'treasury', 1, '1', 'address', 'TConsoLiveTestPayoutDestination123', 'normal', 'queued',
			          clock_timestamp(), 'console-badge-test', clock_timestamp() - interval '3 days',
			          clock_timestamp() - interval '3 days')`, id, f.blockchainID, f.assetID)
		mustExec(t, f.db, `
			UPDATE withdrawals SET status = 'failed', failure_code = 'failed_by_operator', failure_message = 'a test',
			       failure_retryable = FALSE, next_attempt_at = NULL, completed_at = clock_timestamp() - ?::interval,
			       updated_at = clock_timestamp() WHERE id = ?`, failedAgo, id)
	}
	failed("1 hour")
	failed("2 days")
	// One address two payments reached: two rows of the Arrivals tab, each decided on its own.
	arrival := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO unrequested_arrival_incidents (id, blockchain_id, deposit_wallet_id, chain_asset_id, amount)
		VALUES (?, ?, ?, ?, 2)`, arrival, f.blockchainID, f.depositID, f.assetID)
	for range 2 {
		mustExec(t, f.db, `INSERT INTO unrequested_arrival_payments (incident_id, chain_transaction_id, amount) VALUES (?, ?, 1)`,
			arrival, f.recordTransaction(t, f.db, "detected", tronHash()))
	}
	// This network's scanner goes stale: a testnet network is late, a mainnet console counts nothing.
	mustExec(t, f.db, `UPDATE chain_sync_checkpoints SET scanner_stale = true WHERE blockchain_id = ?`, f.blockchainID)

	expect("one of each waits", map[string]string{"nonce cases": "1", "open incidents": "1", "open deposit gaps": "1",
		"open arrivals": "2", "failed payouts": "1", "testnet networks late": "1", "mainnet networks late": "0"})
	// Closed, it waits for nobody.
	mustExec(t, f.db, `UPDATE unrequested_arrival_incidents SET status = 'resolved', closed_at = clock_timestamp() WHERE id = ?`, arrival)
	if got := badgeCount(t, f, "OPEN_ARRIVALS_SQL"); got != "0" {
		t.Errorf("a closed arrival is still counted: %s", got)
	}
}

// What a deposit toast says comes from this read: money arriving at a treasury from outside, in a block or confirmed in
// the last half hour, with whether its network counts it by itself; never a hash, a sender or an address.
func TestTheDepositToastsReadOnlyOutsideMoneyArrivingAtTheTreasury(t *testing.T) {
	t.Cleanup(startPostgres(t))
	treasury, deposit := "TConsoleToastTreasuryAddress000001", "TConsoleToastDepositAddress0000001"
	f := seedPaymentFixture(t, "tron", "2b6653dc", treasury, deposit)

	confirming := f.effect(t, "confirming", "canonical", "provisional", "balance_delta", treasury, "5")
	detected := f.effect(t, "detected", "canonical", "provisional", "balance_delta", treasury, "7.000001")
	confirmed := f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", treasury, "100")
	// Confirmed two hours ago: its toast was said then. A transaction's times are fixed at insert, so it is seeded old.
	old := seededEffect{transactionID: uuid.New(), eventID: uuid.New()}
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_position, state, effective_policy_id, effective_policy_version,
			confirmation_mode, required_confirmation_count, current_confirmation_count, remaining_confirmation_count,
			progress_percent, required_position, confirmed_at, confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, 100, 'confirmed', ?, ?, 'count', ?, ?, 0, 100, 101, now() - interval '2 hours',
		          now() - interval '2 hours', false, now() - interval '3 hours', now() - interval '2 hours')`,
		old.transactionID, f.blockchainID, "0x"+strings.Repeat("b", 64), f.policyID, f.policyVersion,
		requiredConfirmations, requiredConfirmations)
	mustExec(t, f.db, `
		INSERT INTO chain_events (id, blockchain_id, chain_transaction_id, event_key, tx_id, event_kind, source, status,
		       finality, allowlist_revision, event_time)
		VALUES (?, ?, ?, 'toast:old', 'toast:old', 'transfer', 'indexer', 'canonical', 'confirmed', ?, now() - interval '2 hours')`,
		old.eventID, f.blockchainID, old.transactionID, f.revision)
	f.effectOn(t, old, 0, "balance_delta", treasury, "50")
	// Our own sweep into the treasury, a spend from it, a customer's payment and a reverted transfer are no top-ups.
	sweep := f.effect(t, "detected", "canonical", "provisional", "balance_delta", deposit, "-40")
	f.effectOn(t, sweep, 1, "balance_delta", treasury, "40")
	f.effect(t, "confirming", "canonical", "provisional", "balance_delta", treasury, "-10")
	f.effect(t, "detected", "canonical", "provisional", "balance_delta", deposit, "3")
	f.effect(t, "reverted", "orphaned", "provisional", "balance_delta", treasury, "9")

	read := func() []string {
		rows := asConsole(t, f.db, consoleSQL(t, "api/receive.ts", "RECEIVE_ARRIVALS_SQL"))
		var got []string
		for _, row := range rows {
			for column := range row {
				if strings.Contains(column, "hash") || strings.Contains(column, "address") || strings.Contains(column, "sender") {
					t.Errorf("the toasts' read answers %s, which leads to the treasury's address", column)
				}
			}
			got = append(got, fmt.Sprintf("%v %v %v %v", row["chain_transaction_id"], row["amount"], row["state"], row["counted"]))
		}
		sort.Strings(got)
		return got
	}
	want := func(counted bool) []string {
		rows := []string{
			fmt.Sprintf("%s 5 confirming %v", confirming.transactionID, counted),
			fmt.Sprintf("%s 7.000001 detected %v", detected.transactionID, counted),
			fmt.Sprintf("%s 100 confirmed %v", confirmed.transactionID, counted),
		}
		sort.Strings(rows)
		return rows
	}
	if got := read(); !slices.Equal(got, want(false)) {
		t.Errorf("arrivals = %v\nwant       %v", got, want(false))
	}
	// Once the treasury's funding is counted by itself, a confirmed top-up is credited, not left for a Count.
	mustExec(t, f.db, `INSERT INTO treasury_funding_gates (blockchain_id, chain_asset_id, opened_position) VALUES (?, ?, 100)`,
		f.blockchainID, f.assetID)
	if got := read(); !slices.Equal(got, want(true)) {
		t.Errorf("arrivals once counted = %v\nwant                 %v", got, want(true))
	}
}
