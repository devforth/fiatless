package guards

import (
	"sort"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Why the api's role writes no kept total, whichever verb.
const keptTotal = "a kept total; only its triggers write it, as the schema owner"

// Per verb, the tables fiatless_runtime may not touch, each with the mechanism that withholds it. Tests run as the schema
// owner, so a missing GRANT shows only here.
var runtimeWithheld = map[string]map[string]string{
	"SELECT": {
		"admin_console_sessions": "console sign-ins; fiatless_admin owns it",
		"admin_roles":            "console authority; fiatless_admin owns it",
		"admin_users":            "console credentials; fiatless_admin owns it",
		"agent_sessions":         "assistant conversations; fiatless_admin owns them",
		"agent_turns":            "assistant transcripts; fiatless_admin owns them",
		"mcp_connections":        "AI clients' credentials; fiatless_admin owns them",
	},
	"INSERT": {
		"admin_console_sessions":         "console sign-ins; fiatless_admin owns it",
		"admin_roles":                    "console authority; fiatless_admin owns it",
		"admin_users":                    "console credentials; fiatless_admin owns it",
		"agent_sessions":                 "assistant conversations; fiatless_admin owns them",
		"agent_turns":                    "assistant transcripts; fiatless_admin owns them",
		"mcp_connections":                "AI clients' credentials; fiatless_admin owns them",
		"schema_migrations":              "golang-migrate's bookkeeping, written by the migrate container",
		"chain_signer_binding_revisions": "a re-bind's record; only the re-bind door function writes it",
		"retired_payout_references":      "a removed payout's reference; only the start-over function writes it",
		"chain_address_balances":         keptTotal,
		"ledger_account_balances":        keptTotal,
		"wallet_movements":               keptTotal,
	},
	"UPDATE": {
		"admin_console_sessions": "console sign-ins; fiatless_admin owns it",
		"admin_roles":            "console authority; fiatless_admin owns it",
		"admin_users":            "console credentials; fiatless_admin owns it",
		"agent_sessions":         "assistant conversations; fiatless_admin owns them",
		"agent_turns":            "assistant transcripts; fiatless_admin owns them",
		"mcp_connections":        "AI clients' credentials; fiatless_admin owns them",
		"schema_migrations":      "golang-migrate's bookkeeping, written by the migrate container",
		// A no-send proof reads these, so they must not change after signing.
		"signed_transaction_intents": "signed wire evidence is immutable once written; by column grant only its row " +
			"locks are the runtime's",
		"bitcoin_transaction_intents": "signed wire evidence is immutable once written",
		"bitcoin_sweep_intents":       "signed wire evidence is immutable once written",
		"bitcoin_sweep_transaction_links": "the link from a sweep to its chain " +
			"transaction is written once at settlement",
		// The worker only appends; an operator acknowledges through the console's role.
		"treasury_funding_gates": "a treasury gate opens once, at the block its catch-up posted",
		"treasury_incidents":     "an incident is evidence; only fiatless_admin acknowledges it",
		// A count is the evidence behind its adjustment and the pin; the Count only inserts.
		"treasury_counts": "a count is evidence; the Count inserts it and nothing edits it",
		"evm_nonce_consumption_proofs": "a nonce consumption proof is evidence; the EVM payout lane marks it retired, " +
			"by column grant",
		"withdrawal_settlement_rulings": "an operator's ruling is evidence; a stuck payout's two buttons insert it and nothing edits it",
		"evm_nonce_gap_fills": "an operator's fill request is evidence; the payout lane updates only its status " +
			"and signed bytes, by column grant",
		// The recovery doors append; by column grant only a hold's closing, a floor and a reading's tip and hashes.
		"recovery_holds":             "a recovery is evidence; the doors close it by column grant",
		"recovery_index_floors":      "a floor is evidence; recovery-index-floor raises it by column grant",
		"recovery_outflow_decisions": "an operator's decision is evidence; the recovery doors insert it and nothing edits it",
		"recovery_send_readings":     "a reading is evidence; its payout lane inserts it; Bitcoin's replaces the tip and adds hashes by column grant",
		"outbox_events":              "an event is what a merchant is told; the publisher updates only published_at, by column grant",
		// The Hold sends door inserts the hold and deletes it on release; both are audited.
		"payout_send_holds": "a hold is set and released whole; nothing edits it",
		// The Send anyway door appends an operator's release beside its audit row.
		"repeated_payout_releases": "an operator's release is evidence; the door inserts it and nothing edits it",
		"unreadable_transactions":  "what a scanner could not read; it and the Skip door update their columns by grant",
		// Only the append-only trigger stopped these before.
		"audit_events": "the trail is append-only; the runtime inserts and nothing edits",
		// The door and a built-in network's first start write the next revision; none changes.
		"evm_fee_policies":               "a fee policy revision is immutable; the next one replaces it",
		"chain_signer_binding_revisions": "a re-bind's record is append-only; the door function inserts it",
		"transaction_usd_rates":          "each confirmation replaces its rates, a late fill adds only a missing one; nothing edits one",
		"retired_payout_references":      "a removed payout's reference stays taken; the start-over function inserts it",
		"wallets":                        "a wallet keeps its address and root; only a re-bind, as the schema owner, moves one",
		"wallet_meta":                    "a root keeps its network; the lanes write its last index and history by column grant",
		"chain_address_balances":         keptTotal,
		"ledger_account_balances":        keptTotal,
		"wallet_movements":               keptTotal,
	},
	"DELETE": deleteWithheld(),
}

// Listed, not prefix-matched: a table leaving this set is the defect a prefix rule would miss.
func deleteWithheld() map[string]string {
	const evidence = "money-path evidence: the lane appends and advances, never erases"
	const consoleOwned = "console-owned; fiatless_admin owns it"
	withheld := map[string]string{
		"admin_console_sessions":         consoleOwned,
		"admin_roles":                    consoleOwned,
		"admin_users":                    consoleOwned,
		"agent_sessions":                 consoleOwned,
		"agent_turns":                    consoleOwned,
		"mcp_connections":                consoleOwned,
		"schema_migrations":              "golang-migrate's bookkeeping, written by the migrate container",
		"chain_signer_binding_revisions": "a re-bind's record is append-only; the door function inserts it",
		"retired_payout_references":      "a removed payout's reference stays taken; the start-over function inserts it",
		"treasury_freshness":             "a treasury's reading before Fiatless; only a network starting over removes it",
	}
	for _, table := range []string{
		"bitcoin_sweep_broadcast_attempts", "bitcoin_sweep_intents", "bitcoin_sweep_runs",
		"bitcoin_sweep_transaction_links", "bitcoin_transaction_intents",
		"bitcoin_utxo_ingestion_cursors", "bitcoin_utxo_reservations", "bitcoin_utxos",
		"deposit_balance_read_failures", "deposit_balance_readings", "deposit_gap_incidents",
		"evm_nonce_consumption_proofs", "evm_nonce_gap_fills",
		"market_rate_daily", "market_rate_observations", "market_rate_provider_polls", "market_rate_source_states",
		"signed_transaction_intents", "task_health",
		"treasury_counts", "treasury_custody",
		"treasury_funding_gates", "treasury_funding_refusals", "treasury_incidents",
		"webhook_endpoints", "xrpl_account_reserves",
		"withdrawal_settlement_rulings",
		"database_identities", "recovery_holds", "recovery_index_floors", "recovery_outflow_decisions",
		"recovery_send_readings", "repeated_payout_releases", "unreadable_transactions",
	} {
		withheld[table] = evidence
	}
	// An approval, a proof or a posting names its row by id: a row that could be erased could be written again for
	// another address or amount. A network's start-over removes some, as the schema owner.
	for _, table := range []string{
		"asset_allowlist_revisions", "blockchains", "chain_assets", "chain_effects",
		"chain_events", "chain_runtime_identities", "chain_signer_bindings", "chain_sweep_policies",
		"chain_sync_checkpoints", "chain_transactions", "chains", "coins", "confirmation_policies",
		"confirmation_policy_heads", "deposit_wallets", "evm_account_nonce_states",
		"evm_nonce_allocations", "history_backfill_job_assets", "history_backfill_jobs",
		"ledger_accounts", "ledger_chain_transaction_roles", "ledger_postings", "outbound_broadcast_attempts",
		"outbound_reconciliation_cases", "outbox_events",
		"wallet_meta", "wallets", "withdrawal_reservations", "withdrawals",
	} {
		withheld[table] = "no code of the api deletes from it"
	}
	withheld["own_spend_verdicts"] = "the worker restates a verdict, never erases one"
	// A person's switch is turned off or on, never erased; no row reads as on.
	withheld["chain_sweep_switches"] = "a person's auto sweep switch; the door turns it, nothing erases it"
	// No row reads as blocked, so an erased setting would open nothing, and the door never erases it.
	withheld["webhook_private_addresses"] = "a person's private-address setting; the door replaces it"
	// An erased revision would put an older one, or none, back in force.
	withheld["evm_fee_policies"] = "a fee policy revision is immutable; the next one replaces it"
	// The payout approval's one row: the door replaces its values, and an erased row would stop every payout's create.
	withheld["payout_approval_settings"] = "the install's payout approval; the door replaces it, nothing erases it"
	// webhook_deliveries is not withheld: the lane deletes what ended past the replay window.
	withheld["webhook_delivery_totals"] = "a running total of ended deliveries only grows"
	// A lane's reading is restated each cycle; a network's start-over removes it as the schema owner.
	withheld["treasury_payout_headroom"] = "a payout lane's last treasury reading; the lane restates it, never erases it"
	for _, table := range []string{
		"chain_address_balances", "ledger_account_balances", "wallet_movements",
	} {
		withheld[table] = keptTotal
	}
	withheld["audit_events"] = "the trail is append-only; the runtime inserts and nothing erases"
	return withheld
}

func TestRuntimePrivilegeComplementIsExactForEveryVerb(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	for _, privilege := range []string{"SELECT", "INSERT", "UPDATE", "DELETE"} {
		t.Run(privilege, func(t *testing.T) {
			// A SELECT or INSERT of one column opens the table too; an UPDATE of some is named beside its table above.
			held := "has_any_column_privilege"
			if privilege == "UPDATE" || privilege == "DELETE" {
				held = "has_table_privilege"
			}
			var withheld []string
			if err := db.Raw(`
				SELECT c.relname
				  FROM pg_class AS c
				  JOIN pg_namespace AS n ON n.oid = c.relnamespace AND n.nspname = 'public'
				 WHERE c.relkind IN ('r', 'p')
				   AND NOT `+held+`('fiatless_runtime', c.oid, ?)
				 ORDER BY 1
			`, privilege).Scan(&withheld).Error; err != nil {
				t.Fatalf("read %s privileges: %v", privilege, err)
			}

			want := make([]string, 0, len(runtimeWithheld[privilege]))
			for name := range runtimeWithheld[privilege] {
				want = append(want, name)
			}
			sort.Strings(want)

			if strings.Join(withheld, ",") != strings.Join(want, ",") {
				t.Errorf("tables withholding %s from fiatless_runtime = %v, want %v\n"+
					"A table that JOINED this set fails its lane closed with SQLSTATE 42501 "+
					"and a green suite. One that LEFT it has been opened to the application's "+
					"role; if that is intended, delete its entry and say why in the commit.",
					privilege, withheld, want)
			}
			for table, reason := range runtimeWithheld[privilege] {
				if strings.TrimSpace(reason) == "" {
					t.Errorf("%s withholds %s with no reason recorded", table, privilege)
				}
			}
		})
	}

	// Withheld of every table: the row triggers that refuse a DELETE do not fire on it.
	var truncates []string
	if err := db.Raw(`
		SELECT relname FROM pg_class
		 WHERE relnamespace = 'public'::regnamespace AND relkind IN ('r', 'p')
		   AND has_table_privilege('fiatless_runtime', oid, 'TRUNCATE')
		 ORDER BY 1`).Scan(&truncates).Error; err != nil || len(truncates) != 0 {
		t.Errorf("fiatless_runtime may TRUNCATE %v (%v), want no table", truncates, err)
	}

	for _, privilege := range []string{"SELECT", "INSERT", "UPDATE", "DELETE"} {
		if len(runtimeWithheld[privilege]) == 0 {
			t.Fatalf("no table withholds %s at all, not even admin_users; "+
				"the catalog query is wrong or a blanket grant has been issued", privilege)
		}
	}
}

// A column grant reopens a withheld table without showing in the table checks above.
func TestOnlyTheConsoleReachesTheSecondFactorSecret(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	for _, column := range []string{"twofa_secret", "twofa_last_step"} {
		for _, check := range []struct {
			role, privilege string
			want            bool
		}{
			{testutil.PostgresAdminRole, "SELECT", true},
			{testutil.PostgresAdminRole, "UPDATE", true},
			{testutil.PostgresRuntimeRole, "SELECT", false},
			{testutil.PostgresRuntimeRole, "INSERT", false},
			{testutil.PostgresRuntimeRole, "UPDATE", false},
			{testutil.PostgresRuntimeRole, "REFERENCES", false},
		} {
			var held bool
			if err := db.Raw(`SELECT has_column_privilege(?, 'public.admin_users', ?, ?)`,
				check.role, column, check.privilege).Scan(&held).Error; err != nil {
				t.Fatalf("read %s %s on admin_users.%s: %v", check.role, check.privilege, column, err)
			}
			if held != check.want {
				t.Errorf("%s holds %s on admin_users.%s = %t, want %t",
					check.role, check.privilege, column, held, check.want)
			}
		}
	}
}
