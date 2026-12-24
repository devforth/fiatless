package guards

import (
	"sort"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Why the api's role writes no kept total, whichever verb.
const keptTotal = "a kept total; only its triggers write it, as the schema owner"

// The only tables fiatless_runtime may not write; it is the application's sole identity. Tests run as
// the schema owner, so a missing GRANT is invisible anywhere but here.
var runtimeUnwritableTables = map[string]string{
	"admin_users": "console credentials; fiatless_admin owns the console's own tables " +
		"and no backend lane authenticates an operator",
	"admin_roles": "what each console role may do; a role table the " +
		"runtime can write is a privilege escalation with extra steps",
	"admin_console_sessions": "who is signed in to the console; only the console ends a session",
	"agent_sessions":         "the console assistant's conversations; console-owned",
	"agent_turns":            "the console assistant's transcripts; console-owned",
	"mcp_connections":        "the operators' own AI clients' credentials; console-owned",
	"schema_migrations": "golang-migrate's own bookkeeping, written by the migrate " +
		"container as fiatless_schema_owner before the application starts",
	"chain_signer_binding_revisions": "a re-bind's record; only the re-bind door function writes it, as its owner",
	"retired_payout_references":      "a started-over network's payout references; only the start-over function writes them",
	"withdrawal_refund_codes":        "the codes a refunded attempt may name ship with the schema; the lease fence reads them",
	"chain_address_balances":         keptTotal,
	"ledger_account_balances":        keptTotal,
	"treasury_posted_balances":       keptTotal,
	"wallet_movements":               keptTotal,
}

func TestRuntimeCanWriteEveryTableItIsNotDeliberatelyKeptOutOf(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	var unwritable []string
	if err := db.Raw(`
		SELECT c.relname
		  FROM pg_class AS c
		  JOIN pg_namespace AS n ON n.oid = c.relnamespace AND n.nspname = 'public'
		 WHERE c.relkind = 'r'
		   AND NOT has_table_privilege('fiatless_runtime', c.oid, 'INSERT')
		 ORDER BY 1
	`).Scan(&unwritable).Error; err != nil {
		t.Fatalf("read table privileges: %v", err)
	}
	if len(unwritable) == 0 {
		t.Fatal("no table is withheld from fiatless_runtime at all, not even admin_users; " +
			"the catalog dump is wrong or a blanket grant has been issued")
	}

	want := make([]string, 0, len(runtimeUnwritableTables))
	for name := range runtimeUnwritableTables {
		want = append(want, name)
	}
	sort.Strings(want)

	if strings.Join(unwritable, ",") != strings.Join(want, ",") {
		t.Errorf("tables fiatless_runtime cannot write = %v, want %v\n"+
			"A table that JOINED this set will fail its lane closed at runtime with "+
			"SQLSTATE 42501 while every test stays green (see the comment above). A "+
			"table that LEFT it has been opened to the application's role; if that is "+
			"intended, delete its entry and say why in the commit.",
			unwritable, want)
	}

	for name, reason := range runtimeUnwritableTables {
		if strings.TrimSpace(reason) == "" {
			t.Errorf("%s is withheld from the runtime with no reason recorded", name)
		}
	}
}

// Per verb, the tables fiatless_runtime may not touch, each with the mechanism that withholds it.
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
		"withdrawal_refund_codes":        "the refunded codes ship with the schema",
		"chain_address_balances":         keptTotal,
		"ledger_account_balances":        keptTotal,
		"treasury_posted_balances":       keptTotal,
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
		"xrpl_supported_issuers": "an admitted issuer is immutable evidence; " +
			"approve-xrpl-issuer inserts, nothing edits",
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
		"evm_nonce_consumption_proofs": "a nonce consumption proof is evidence; the lanes insert it " +
			"and nothing edits it",
		"evm_nonce_proof_retirements":   "a nonce answer's retirement is evidence; the lanes insert it and nothing edits it",
		"withdrawal_settlement_rulings": "an operator's ruling is evidence; settle-payout inserts it and nothing edits it",
		"evm_nonce_gap_fills": "an operator's fill request is evidence; the payout lane updates only its status " +
			"and signed bytes, by column grant",
		// The recovery doors append; by column grant only a hold's acceptance and reach, and a floor.
		"recovery_holds":             "a recovery is evidence; the doors widen and accept it by column grant",
		"recovery_index_floors":      "a floor is evidence; recovery-index-floor raises it by column grant",
		"recovery_outflow_decisions": "an operator's decision is evidence; the recovery doors insert it and nothing edits it",
		"recovery_send_readings":     "a reading is evidence; the EVM payout lane inserts it and nothing edits it",
		// The Hold sends door inserts the hold and deletes it on release; both are audited.
		"payout_send_holds": "a hold is set and released whole; nothing edits it",
		// The Send anyway door appends an operator's release beside its audit row.
		"repeated_payout_releases": "an operator's release is evidence; the door inserts it and nothing edits it",
		// Only the append-only trigger stopped these before.
		"audit_events": "the trail is append-only; the runtime inserts and nothing edits",
		// The door and a built-in network's first start write the next revision; none changes.
		"evm_fee_policies":               "a fee policy revision is immutable; the next one replaces it",
		"chain_signer_binding_revisions": "a re-bind's record is append-only; the door function inserts it",
		"transaction_usd_rates":          "each confirmation replaces its rates, a late fill adds only a missing one; nothing edits one",
		"pending_own_spend_verdicts":     "a pending transaction's verdicts are kept once and dropped whole when their inputs change",
		"retired_payout_references":      "a removed payout's reference stays taken; the start-over function inserts it",
		"withdrawal_refund_codes":        "the refunded codes ship with the schema",
		// Nothing resolved a conflict; the row is the evidence a halt points to.
		"chain_ingest_conflicts":   "an ingest conflict is evidence; the writer inserts it and nothing edits it",
		"chain_address_balances":   keptTotal,
		"ledger_account_balances":  keptTotal,
		"treasury_posted_balances": keptTotal,
		"wallet_movements":         keptTotal,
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
		"withdrawal_refund_codes":        "the refunded codes ship with the schema",
	}
	for _, table := range []string{
		"bitcoin_sweep_broadcast_attempts", "bitcoin_sweep_intents", "bitcoin_sweep_runs",
		"bitcoin_sweep_transaction_links", "bitcoin_transaction_intents",
		"bitcoin_utxo_ingestion_cursors", "bitcoin_utxo_reservations", "bitcoin_utxos",
		"deposit_balance_read_failures", "deposit_balance_readings", "deposit_gap_incidents",
		"evm_nonce_consumption_proofs", "evm_nonce_gap_fills", "evm_nonce_proof_retirements",
		"market_rate_daily", "market_rate_observations", "market_rate_provider_polls", "market_rate_source_states",
		"signed_transaction_intents", "task_health",
		"treasury_counts", "treasury_custody",
		"treasury_funding_gates", "treasury_funding_refusals", "treasury_incidents",
		"webhook_endpoints", "xrpl_account_reserves",
		"xrpl_supported_issuers", "xrpl_trust_lines",
		"withdrawal_settlement_rulings",
		"database_identities", "recovery_holds", "recovery_index_floors", "recovery_outflow_decisions",
		"recovery_send_readings", "repeated_payout_releases",
	} {
		withheld[table] = evidence
	}
	// An approval, a proof or a posting names its row by id: a row that could be erased could be written again for
	// another address or amount. A network's start-over removes some, as the schema owner.
	for _, table := range []string{
		"asset_allowlist_revisions", "blockchains", "chain_assets", "chain_effects", "chain_event_observations",
		"chain_events", "chain_runtime_identities", "chain_signer_bindings", "chain_sweep_policies",
		"chain_sync_checkpoints", "chain_transactions", "chains", "coins", "confirmation_policies",
		"confirmation_policy_heads", "deposit_wallets", "evm_account_nonce_states",
		"evm_nonce_allocations", "history_backfill_job_assets", "history_backfill_jobs",
		"ledger_accounts", "ledger_chain_transaction_roles", "ledger_postings", "outbound_broadcast_attempts",
		"outbound_canonical_reorg_account_fences", "outbound_canonical_reorg_cases",
		"outbound_canonical_reorg_posting_links", "outbound_reconciliation_cases", "outbox_events",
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
	// webhook_deliveries is not withheld: the lane deletes what ended past the replay window, and its trigger refuses
	// any other delete.
	withheld["webhook_delivery_totals"] = "a running total of ended deliveries only grows"
	// A lane's reading is restated each cycle; a network's start-over removes it as the schema owner.
	withheld["treasury_payout_headroom"] = "a payout lane's last treasury reading; the lane restates it, never erases it"
	for _, table := range []string{
		"chain_address_balances", "ledger_account_balances", "treasury_posted_balances", "wallet_movements",
	} {
		withheld[table] = keptTotal
	}
	withheld["audit_events"] = "the trail is append-only; the runtime inserts and nothing erases"
	withheld["chain_ingest_conflicts"] = "an ingest conflict is evidence; the writer inserts it and nothing erases"
	return withheld
}

func TestRuntimePrivilegeComplementIsExactForEveryVerb(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	for _, privilege := range []string{"SELECT", "INSERT", "UPDATE", "DELETE"} {
		t.Run(privilege, func(t *testing.T) {
			var withheld []string
			if err := db.Raw(`
				SELECT c.relname
				  FROM pg_class AS c
				  JOIN pg_namespace AS n ON n.oid = c.relnamespace AND n.nspname = 'public'
				 WHERE c.relkind IN ('r', 'p')
				   AND NOT has_table_privilege('fiatless_runtime', c.oid, ?)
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
