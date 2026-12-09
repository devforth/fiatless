package solanaoutbound

import (
	"testing"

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

// The schema's half: rent past its hold posts only beside an incident naming exactly the overrun, on a hold that names
// nothing else. Each rewrite sorts before the guards and alters what settlement writes, as a broken settlement would.
func TestRentPastItsHoldNeedsTheIncidentThatNamesIt(t *testing.T) {
	const consumption = "reservation consumption must reference its matching settlement debit within the held amount"
	const reservation = "withdrawal settlement posting requires one matching consumed reservation"
	for _, test := range []struct {
		name, table, rewrite string
		// The reservation guard, off, lets the posting guard answer.
		unguarded bool
		refusal   string
	}{
		{"named one lamport short", "treasury_incidents", "NEW.amount := NEW.amount + 0.000000001", false, consumption},
		{"named as a fee's overrun", "treasury_incidents", "NEW.kind := 'fee_hold_overrun'", false, consumption},
		{"named one lamport short, to the posting guard", "treasury_incidents",
			"NEW.amount := NEW.amount + 0.000000001", true, reservation},
		{"named as a fee's overrun, to the posting guard", "treasury_incidents",
			"NEW.kind := 'fee_hold_overrun'", true, reservation},
		{"on a hold named partial", "withdrawal_reservations", `IF NEW.status = 'consumed' AND
			NEW.purpose = 'account_rent' THEN NEW.release_reason_code := 'rent_partially_charged'; END IF`,
			false, reservation},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newSPLFixture(t)
			f.seedTreasuryWallet(t)
			f.landWithRentPaid(t, f.signToAFundedAddress(t, treasuryNode{missing: true}), 700_001,
				destinationRentLamports+1_000)
			mustExec(t, f.db, `CREATE FUNCTION public.zz_rewrite() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN `+test.rewrite+`; RETURN NEW; END $$`)
			mustExec(t, f.db, `CREATE TRIGGER a_rewrite BEFORE INSERT OR UPDATE ON `+test.table+`
				FOR EACH ROW EXECUTE FUNCTION public.zz_rewrite()`)
			if test.unguarded {
				mustExec(t, f.db, `ALTER TABLE withdrawal_reservations
					DISABLE TRIGGER withdrawal_reservations_identity_guard`)
			}
			assertPostgresRefusal(t, f.settleAsRuntime(t), "23514", test.refusal)
			if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`, f.withdrawalID); got != "broadcast" {
				t.Fatalf("payout is %s after a refused settlement, want broadcast", got)
			}
		})
	}
}
