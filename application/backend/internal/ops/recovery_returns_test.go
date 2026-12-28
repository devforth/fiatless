package ops

import (
	"fmt"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The backup holds payments their shop had sent to an address, and the lost database may have sent any that did not
// land here. The accept ends their unsent sends and asks each shop again; what is paid already, or waits for a person,
// stays.
func TestAnAcceptedRecoveryAsksAgainAboutPaymentsOnTheirWay(t *testing.T) {
	t.Parallel()
	f := newRecoveryFixture(t)
	const shop = "TPyNPixJNqQ5T2wtCvT7DE4D66JUrBn2Ew"
	holds, wallets := map[string]uuid.UUID{}, map[string]uuid.UUID{}
	for _, name := range []string{"queued", "answered", "gone", "paid", "undecided"} {
		wallets[name] = testutil.SeedDepositWallet(t, f.db, f.network, "returns-"+name)
		payment := testutil.SeedCustomerPayment(t, f.db, wallets[name], f.native, "7")
		if name == "undecided" {
			testutil.HoldPayment(t, f.db, payment, wallets[name], f.native)
			testutil.MustExec(t, f.db, `UPDATE payment_holds SET status = 'needs_approval', destination_address = ?,
				answered_at = clock_timestamp(), reason = 'over a limit' WHERE chain_transaction_id = ?`, shop, payment)
			continue
		}
		holds[name] = testutil.SendHeldPayment(t, f.db, payment, wallets[name], f.native, shop)
	}
	queued := testutil.QueueSend(t, f.db, holds["queued"], "6", "1100000")
	testutil.SeedCustomerPayment(t, f.db, wallets["gone"], f.native, "-7")
	paid := testutil.QueueSend(t, f.db, holds["paid"], "6", "1100000")
	landed := testutil.SeedCustomerPayment(t, f.db, wallets["paid"], f.native, "-6")
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			UPDATE withdrawals SET status = 'confirmed', broadcast_at = clock_timestamp(), next_attempt_at = NULL,
			       tx_hash = debit.tx_hash, chain_transaction_id = debit.id, completed_at = clock_timestamp()
			  FROM chain_transactions AS debit WHERE debit.id = ? AND withdrawals.id = ?`, landed, paid)
	})
	f.begin(t)
	f.scanned(t)

	_, listed, found := strings.Cut(f.status(t), "Held payments on their way to a shop's address, whose shop recovery-accept asks again:")
	listed, _, _ = strings.Cut(listed, "\n\n")
	for name, hold := range holds {
		if want := name != "paid"; strings.Contains(listed, hold.String()) != want || !found {
			t.Errorf("recovery-status lists the %s payment: %t, want %t:\n%s", name, !want, want, listed)
		}
	}
	accepted, err := f.accept(t)
	if err != nil {
		t.Fatal(err)
	}
	if asked := len(accepted.Plan.HeldPayments); asked != 3 {
		t.Fatalf("the accept asked %d shops again, want 3", asked)
	}
	for name, want := range map[string]string{
		"queued": "waiting/restored", "answered": "waiting/restored", "gone": "waiting/money_already_left",
		"paid": "sending/" + shop, "undecided": "needs_approval/" + shop + "/over a limit",
	} {
		if got := f.scalar(t, `SELECT concat_ws('/', status, destination_address, reason) FROM payment_holds
			WHERE deposit_wallet_id = ?`, wallets[name]); got != want {
			t.Errorf("the %s payment is %s, want %s", name, got, want)
		}
	}
	if got := f.scalar(t, `SELECT status || '/' || failure_code FROM withdrawals WHERE id = ?`, queued); got != "failed/backup_restored" {
		t.Errorf("the unsent send is %s, want it ended", got)
	}
	if got := f.scalar(t, `SELECT metadata->>'held_payments_asked_again' FROM audit_events WHERE action = 'recovery.accepted'
		AND metadata ? 'held_payments_asked_again'`); strings.Count(got, "-") != 3*4 {
		t.Errorf("the accept's audit names %s, want the three payments asked about", got)
	}
}

// A send that may still land here keeps the accept waiting, as a payout does.
func TestARecoveryWaitsForAHeldPaymentsSendThatMayLand(t *testing.T) {
	t.Parallel()
	f := newRecoveryFixture(t)
	wallet := testutil.SeedDepositWallet(t, f.db, f.network, "returns-signed")
	send := testutil.QueueSend(t, f.db, testutil.SendHeldPayment(t, f.db,
		testutil.SeedCustomerPayment(t, f.db, wallet, f.native, "7"), wallet, f.native, "TPyNPixJNqQ5T2wtCvT7DE4D66JUrBn2Ew"),
		"6", "1100000")
	testutil.WithTriggersDisabled(t, f.db, "signed_transaction_intents", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO signed_transaction_intents (id, withdrawal_id, blockchain_id, chain_asset_id, signing_generation,
			       withdrawal_fencing_token, protocol, protocol_identity, tx_hash, signed_transaction_bytes,
			       signed_transaction_sha256, signer_key_reference, signed_by, signed_at, tron_expiration)
			VALUES (gen_random_uuid(), ?, ?, ?, 1, 1, 'tron', '{}'::jsonb, ?, '\x01', ?, 'key', 'returns-test', now(),
			        now() + interval '20 hours')`, send, f.network, f.native, fmt.Sprintf("%064x", 77), make([]byte, 32))
	})
	f.begin(t)
	f.scanned(t)
	if _, err := f.accept(t); err == nil || !strings.Contains(err.Error(), "signed a transaction that may still land") {
		t.Fatalf("the accept beside a send that may land = %v, want it to wait", err)
	}
	if got := f.scalar(t, `SELECT status FROM payment_holds`); got != "sending" {
		t.Fatalf("the refused accept left the held payment %s, want sending", got)
	}
}
