package schemaupgrade

import (
	"sort"
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

// runtimeUnwritableTables are the public tables fiatless_runtime may NOT write,
// and the reason for each. Everything else in the schema it must be able to
// write, because it is the only identity the application has: cmd/fiatless
// connects with the configured DSN and internal/config refuses any DSN whose
// user is not this role.
//
// WHY THIS IS ASSERTED AS THE COMPLEMENT. Two whole lanes shipped dead because a
// GRANT was missing, and the suite stayed green through both, because
// testutil.NewPostgresDB opens every test database as fiatless_schema_owner --
// which owns every table and may do anything. No test exercised a privilege, so
// no test could see the hole.
//
//   - xrpl_supported_issuers had SELECT and no INSERT (version 8), so
//     `fiatless approve-xrpl-issuer` failed with 42501 on every deployment and
//     no XRPL issued currency could be admitted or paid out. Fixed in 22.
//   - fifteen of seventeen evm_sweep_* tables had no INSERT, so the
//     chain-neutral sweep lane raised `permission denied` every ten seconds
//     while /readyz reported the money lane healthy. Fixed in 23.
//
// Enumerating what each lane needs would have missed both, because nobody knew
// to enumerate them. Asking the complement -- "what can the application NOT
// write, and is that deliberate?" -- catches a lane nobody has written yet, on
// the day its table is created.
var runtimeUnwritableTables = map[string]string{
	"admin_users": "console credentials; fiatless_admin owns the console's own tables " +
		"and no backend lane authenticates an operator",
	"admin_roles": "what each console role may do (migration 19); a role table the " +
		"runtime can write is a privilege escalation with extra steps",
	"schema_migrations": "golang-migrate's own bookkeeping, written by the migrate " +
		"container as fiatless_schema_owner before the application starts",
	"chain_sweep_policies": "a sweep policy decides that other people's money moves " +
		"(migration 33); the console door writes it as fiatless_admin, naming an " +
		"operator and a reason, and the runtime only reads the policy set at " +
		"composition. A runtime that could write its own thresholds could widen " +
		"what it sweeps without anyone signing for it",
}

// TestRuntimeCanWriteEveryTableItIsNotDeliberatelyKeptOutOf.
//
// Both directions. A table that JOINS the unwritable set is a lane that will
// fail closed at runtime with 42501 and a green suite -- the defect this test
// exists for. A table that LEAVES it is the application's identity reaching
// into the console's, which is the opposite defect and just as deliberate.
func TestRuntimeCanWriteEveryTableItIsNotDeliberatelyKeptOutOf(t *testing.T) {
	t.Cleanup(startPostgres(t))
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

	// A reason that is not there is a reason nobody checked.
	for name, reason := range runtimeUnwritableTables {
		if strings.TrimSpace(reason) == "" {
			t.Errorf("%s is withheld from the runtime with no reason recorded", name)
		}
	}
}

// runtimeWithheld is the complement, per privilege: the public tables
// fiatless_runtime may NOT exercise that verb on, and why.
//
// THE TEST ABOVE ASKED ONLY ABOUT INSERT. On this schema that covers 3 of the
// 59 withheld (table, privilege) pairs: SELECT is withheld on 2, UPDATE on 10
// and DELETE on 44, and none of those was asserted anywhere. Dropping UPDATE
// on chain_sync_checkpoints in a future migration applies through all 32
// versions with no proof catching it, the INSERT-only test stays green, and
// every scanner reads its checkpoint and never advances it.
//
// A reason here is not prose. Each entry names the mechanism that withholds
// the verb -- a trigger that refuses it, an explicit REVOKE, or the ownership
// boundary -- so that an entry can be checked rather than believed.
var runtimeWithheld = map[string]map[string]string{
	"SELECT": {
		"admin_roles": "console authority; fiatless_admin owns it",
		"admin_users": "console credentials; fiatless_admin owns it",
	},
	"INSERT": {
		"admin_roles":          "console authority; fiatless_admin owns it",
		"chain_sweep_policies": "a sweep policy is operator configuration with money meaning; the console door writes it as fiatless_admin and the runtime only reads the policy set at composition",
		"admin_users":          "console credentials; fiatless_admin owns it",
		"schema_migrations":    "golang-migrate's bookkeeping, written by the migrate container",
	},
	"UPDATE": {
		"admin_roles":          "console authority; fiatless_admin owns it",
		"chain_sweep_policies": "a sweep policy is operator configuration with money meaning; the console door writes it as fiatless_admin and the runtime only reads the policy set at composition",
		"admin_users":          "console credentials; fiatless_admin owns it",
		"schema_migrations":    "golang-migrate's bookkeeping, written by the migrate container",
		"xrpl_supported_issuers": "an admitted issuer is immutable evidence; " +
			"approve-xrpl-issuer inserts, nothing edits",
		// The five protocol sidecars: signed bytes and their wire parameters are
		// what a no-send proof reads, so a row that could be edited after signing
		// would let the evidence disagree with what reached the chain.
		"bitcoin_transaction_intents": "signed wire evidence is immutable once written",
		"solana_transaction_intents":  "signed wire evidence is immutable once written",
		"tron_transaction_intents":    "signed wire evidence is immutable once written",
		"xrpl_transaction_intents":    "signed wire evidence is immutable once written",
		"bitcoin_sweep_intents":       "signed wire evidence is immutable once written",
		"bitcoin_sweep_transaction_links": "the link from a sweep to its chain " +
			"transaction is written once at settlement",
	},
	"DELETE": deleteWithheld(),
}

// deleteWithheld is the widest set and has one rule behind it, stated in
// migration 23: these tables are the evidence of what the lanes did with money.
// The application appends and advances state; it never erases. Listing each
// table rather than matching a prefix is deliberate -- a table that LEAVES this
// set is the defect the test exists to catch, and a prefix rule would not see
// it.
func deleteWithheld() map[string]string {
	const evidence = "money-path evidence: the lane appends and advances, never erases (migration 23)"
	const consoleOwned = "console-owned; fiatless_admin owns it"
	withheld := map[string]string{
		"chain_sweep_policies": "a sweep policy is operator configuration with money meaning; the console door writes it as fiatless_admin and the runtime only reads the policy set at composition",
		"admin_roles":          consoleOwned,
		"admin_users":          consoleOwned,
		"schema_migrations":    "golang-migrate's bookkeeping, written by the migrate container",
	}
	for _, table := range []string{
		"bitcoin_sweep_broadcast_attempts", "bitcoin_sweep_intents", "bitcoin_sweep_runs",
		"bitcoin_sweep_transaction_links", "bitcoin_transaction_intents",
		"bitcoin_utxo_ingestion_cursors", "bitcoin_utxo_reservations", "bitcoin_utxos",
		"evm_sweep_balance_observations", "evm_sweep_broadcast_attempts",
		"evm_sweep_canonical_reorg_account_fences", "evm_sweep_canonical_reorg_cases",
		"evm_sweep_erc20_balance_observations", "evm_sweep_erc20_plan_legs",
		"evm_sweep_erc20_plans", "evm_sweep_fee_reservations", "evm_sweep_fee_settlements",
		"evm_sweep_items", "evm_sweep_leg_executions", "evm_sweep_native_plans",
		"evm_sweep_nonce_allocations", "evm_sweep_reconciliation_cases", "evm_sweep_sessions",
		"evm_sweep_signed_transaction_intents", "evm_sweep_transaction_links",
		"market_rate_observations", "market_rate_provider_polls", "market_rate_source_states",
		"solana_sweep_transaction_intents", "solana_transaction_intents", "task_health",
		"tron_sweep_transaction_intents", "tron_transaction_intents",
		"webhook_deliveries", "webhook_endpoints", "xrpl_account_reserves",
		"xrpl_supported_issuers", "xrpl_sweep_account_reserves",
		"xrpl_sweep_transaction_intents", "xrpl_transaction_intents", "xrpl_trust_lines",
	} {
		withheld[table] = evidence
	}
	return withheld
}

// TestRuntimePrivilegeComplementIsExactForEveryVerb.
//
// The same both-directions rule as the INSERT test above, for all four verbs.
// A pair that JOINS a withheld set is a lane that fails closed at runtime with
// 42501 behind a green suite; a pair that LEAVES one is the application's
// identity reaching somewhere deliberate care put it out of.
func TestRuntimePrivilegeComplementIsExactForEveryVerb(t *testing.T) {
	t.Cleanup(startPostgres(t))
	db := testutil.NewPostgresDB(t)

	for _, privilege := range []string{"SELECT", "INSERT", "UPDATE", "DELETE"} {
		privilege := privilege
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

	// A privilege withheld from nothing means the query matched nothing, not
	// that the schema is open: SELECT and INSERT are withheld on the console's
	// own tables under every reading of this schema.
	for _, privilege := range []string{"SELECT", "INSERT", "UPDATE", "DELETE"} {
		if len(runtimeWithheld[privilege]) == 0 {
			t.Fatalf("no table withholds %s at all, not even admin_users; "+
				"the catalog query is wrong or a blanket grant has been issued", privilege)
		}
	}
}
