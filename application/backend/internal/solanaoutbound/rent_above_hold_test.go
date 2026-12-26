package solanaoutbound

import (
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

// The treasury's wallets row, which an incident names.
func (f *fixture) seedTreasuryWallet(t *testing.T) {
	t.Helper()
	metaID := uuid.New()
	testutil.SeedCustodyRoot(t, f.db, metaID, f.blockchainID, sourcePubkey)
	mustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 0, 'm/44h/501h/0h', now(), now())`, uuid.New(), sourcePubkey, metaID)
}

const rentIncidents = `SELECT COALESCE(string_agg(kind || ':' || trim_scale(amount)::text, ',' ORDER BY kind), '-')
	FROM treasury_incidents WHERE blockchain_id = ?`

// The Rent sysvar rose after the lane read the minimum, so CreateIdempotent charged more than the whole minimum it
// held: the payout settles at what the chain charged, beside the incident naming the overrun for an operator.
func TestRentChargedAboveItsHoldSettlesBesideAnIncident(t *testing.T) {
	f := newSPLFixture(t)
	f.seedTreasuryWallet(t)
	f.landWithRentPaid(t, f.signToAFundedAddress(t, treasuryNode{missing: true}), 700_001, destinationRentLamports+1_000)
	if err := f.settleAsRuntime(t); err != nil {
		t.Fatalf("settle a payout charged rent above its hold: %v", err)
	}
	want := "confirmed/-: - holds=account_rent:consumed,network_fee:consumed,principal:consumed " +
		"postings=network_fee:0.000005,principal:2.5,rent:0.00204028 events=payout.confirmed"
	if got := f.scalar(t, settledPayout, f.withdrawalID); got != want {
		t.Fatalf("payout settled\n%s\nwant\n%s", got, want)
	}
	if got := f.scalar(t, rentIncidents, f.blockchainID); got != "rent_hold_overrun:-0.000001" {
		t.Fatalf("incidents %s, want the 1,000-lamport overrun named", got)
	}
}

// Rent is posted to the lamport the chain charged, on a hold that calls it partial only where it is; past the hold it
// waits for the incident that names the whole overrun, since that alone tells an operator.
func TestRentPastItsHoldSettlesOnlyAsChargedAndNamed(t *testing.T) {
	rewrite := func(table, change string) string {
		return `CREATE FUNCTION public.zz_rewrite() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN ` + change + `; RETURN NEW; END $$;
			CREATE TRIGGER a_rewrite BEFORE INSERT OR UPDATE ON ` + table + `
				FOR EACH ROW EXECUTE FUNCTION public.zz_rewrite()`
	}
	for _, test := range []struct{ name, change, refusal string }{
		{"one lamport more than the chain charged", rewrite("ledger_postings",
			`IF NEW.role = 'rent' THEN NEW.amount := NEW.amount + 0.000000001; END IF`),
			"rent settlement requires the landed transaction to have paid the rent"},
		{"on a hold named partial", rewrite("withdrawal_reservations", `IF NEW.status = 'consumed' AND
			NEW.purpose = 'account_rent' THEN NEW.release_reason_code := 'rent_partially_charged'; END IF`),
			"withdrawal settlement posting requires one matching consumed reservation"},
		{"named one lamport short", `INSERT INTO treasury_incidents
				(blockchain_id, chain_transaction_id, wallet_id, chain_asset_id, amount, kind)
			SELECT spent.blockchain_id, spent.id, wallet.id, asset.id, -0.000000999, 'rent_hold_overrun'
			  FROM chain_transactions AS spent, wallets AS wallet, chain_assets AS asset
			 WHERE asset.blockchain_id = spent.blockchain_id AND asset.standard = 'native'`,
			outbound.ErrRentOverrunUnnamed.Error()},
		{"with no wallet of ours to name", `WITH gone AS (DELETE FROM wallets RETURNING id)
			DELETE FROM wallet_movements WHERE wallet_id IN (SELECT id FROM gone)`, outbound.ErrRentOverrunUnnamed.Error()},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newSPLFixture(t)
			f.seedTreasuryWallet(t)
			f.landWithRentPaid(t, f.signToAFundedAddress(t, treasuryNode{missing: true}), 700_001,
				destinationRentLamports+1_000)
			mustExec(t, f.db, test.change)
			if err := f.settleAsRuntime(t); err == nil || !strings.Contains(err.Error(), test.refusal) {
				t.Fatalf("settle = %v, want %q", err, test.refusal)
			}
			if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`, f.withdrawalID); got != "broadcast" {
				t.Fatalf("payout is %s after a refused settlement, want broadcast", got)
			}
		})
	}
}
