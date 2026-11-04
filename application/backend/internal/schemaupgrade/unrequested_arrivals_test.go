package schemaupgrade

import (
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"

	"fiatless/internal/sqlfrag"
)

const (
	unrequestedArrivalsVersion = "95_an_asset_a_customer_address_did_not_request_waits_for_an_operator"
	unrequestedArrivalsView    = "VIEW public.unrequested_arrivals AS"
)

// The worker, the door and the upgrade count by customer_payments' rule: a change to the fragment needs a migration.
// The newest view tests it last in the payment's grouped arrivals, once per payment and asset.
func TestUnrequestedArrivalsApplySentByOwnWalletVerbatim(t *testing.T) {
	definitions := viewDefinitions(t, unrequestedArrivalsView, 2)
	newest := definitions[len(definitions)-1]
	view := strings.Join(strings.Fields(migrationFunction(t, newest, unrequestedArrivalsView, ";\n")), " ")
	rule := "AND NOT " + strings.Join(strings.Fields(sqlfrag.SentByOwnWallet("payment", "paid.chain_asset_id")), " ") +
		" ) AS unrequested"
	if !strings.Contains(view, rule) {
		t.Errorf("%s: unrequested_arrivals does not end its grouped arrivals with sqlfrag.SentByOwnWallet:\nview: %s\n"+
			"rule: %s", newest, view, rule)
	}
}

// The up replaces nothing, so the down restores nothing: it drops what the up created and creates nothing.
func TestTheUnrequestedArrivalDownDropsWhatItsUpCreated(t *testing.T) {
	up, down := migrationText(t, unrequestedArrivalsVersion+".up.sql"), migrationText(t, unrequestedArrivalsVersion+".down.sql")
	if strings.Contains(strings.ToUpper(up), "OR REPLACE") || strings.Contains(up, "ALTER TABLE public.deposit") {
		t.Fatal("the up changes an object that existed before it, so its down must restore that object")
	}
	created := regexp.MustCompile(`CREATE (VIEW|TABLE|FUNCTION) (public\.[a-z_]+)`).FindAllStringSubmatch(up, -1)
	if len(created) != 3 {
		t.Fatalf("the up creates %v, want a view, a table and a function", created)
	}
	for _, object := range created {
		if !strings.Contains(down, "DROP "+object[1]+" "+object[2]) {
			t.Errorf("the down does not drop %s %s", object[1], object[2])
		}
	}
	if regexp.MustCompile(`\bCREATE\b`).MatchString(down) {
		t.Error("the down creates something the up never replaced")
	}
}

// What arrived before the upgrade is raised by the upgrade itself, our own top-up left out.
func TestUpgradingRaisesWhatAlreadyArrivedUnrequested(t *testing.T) {
	t.Cleanup(startPostgres(t))
	const treasury = "TUnrequestedUpgradeTreasury000001"
	f := seedPaymentFixture(t, "tron", "2b6653dc", treasury, "TUnrequestedUpgradeDeposit00000001")
	// A second customer who requested nothing: whatever arrives there is unrequested.
	second, address := uuid.New(), "TUnrequestedUpgradeDeposit00000002"
	mustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, index, derivation_path)
		SELECT ?, ?, meta_id, 2, 'm/44h/0h/0h/0/2' FROM wallets WHERE id = ?`, second, address, f.walletID)
	mustExec(t, f.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, requested_address_type,
			actual_address_type, address, status, next_attempt_at, completed_at, requested_by
		) VALUES (?, ?, ?, 'customer-unrequested', 'default', 'default', ?, 'active', NULL, now(), 'upgrade test')`,
		second, f.blockchainID, second, address)
	f.transfer(t, address, "3", "TUnrequestedUpgradeOutsider000001")
	f.transfer(t, address, "0.5", treasury)
	// A token not yet active is decoded, and still never raised.
	inactive := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_assets (
			id, blockchain_id, coin_id, asset_key, standard, amount_model, decimals, identity, registered_revision
		) SELECT ?, blockchain_id, coin_id, 'tron:trc20:TUnrequestedUpgradeInactiveToken01', 'tron_trc20',
		         'atomic_integer', 6, '{"contract_address": "TUnrequestedUpgradeInactiveToken01"}', registered_revision
		    FROM chain_assets WHERE id = ?`, inactive, f.assetID)
	mustExec(t, f.db, `
		INSERT INTO chain_asset_states (
			chain_asset_id, blockchain_id, state, reason_code, deposit_enabled, withdraw_enabled, allowlist_revision,
			verification
		) SELECT ?, blockchain_id, 'pending_validation', 'awaiting_verification', false, false, allowlist_revision,
		         '{"source": "test"}'
		    FROM chain_asset_states WHERE chain_asset_id = ?`, inactive, f.assetID)
	token := f.transfer(t, address, "9", "TUnrequestedUpgradeOutsider000001")
	mustExec(t, f.db, `UPDATE chain_effects SET chain_asset_id = ? WHERE event_id = ?`, inactive, token.eventID)

	mustExec(t, f.db, `DROP TABLE public.unrequested_arrival_dismissals;
		DROP TABLE public.unrequested_arrival_incidents;
		DROP FUNCTION public.guard_unrequested_arrival_incident();
		DROP VIEW public.unrequested_arrivals`)
	mustExec(t, f.db, migrationText(t, unrequestedArrivalsVersion+".up.sql"))

	var raised []string
	if err := f.db.Raw(`
		SELECT deposit_wallet_id::text || ' ' || trim_scale(amount)::text || ' ' || status
		  FROM unrequested_arrival_incidents ORDER BY 1`).Scan(&raised).Error; err != nil {
		t.Fatal(err)
	}
	if want := second.String() + " 3 open"; len(raised) != 1 || raised[0] != want {
		t.Fatalf("after the upgrade, incidents = %q, want %q", raised, want)
	}
}
