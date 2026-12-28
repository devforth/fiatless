package schemarules

import (
	"testing"

	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The rules of a payment's hold, asked as the api's role.
func TestAPaymentsHoldOpensWaitingKeepsItsPaymentAndEndsReleased(t *testing.T) {
	t.Parallel()
	f := seedLiveFixture(t)
	payment, other := f.recordTransaction(t, f.db, "detected", tronHash()), f.recordTransaction(t, f.db, "detected", tronHash())
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(db *gorm.DB) {
		insert := func(columns, values string, args ...any) error {
			return db.Exec(`INSERT INTO payment_holds (blockchain_id, deposit_wallet_id, chain_asset_id, chain_transaction_id,
				amount`+columns+`) VALUES (?, ?, ?, ?, `+values+`)`,
				append([]any{f.blockchainID, f.depositID, f.assetID, payment}, args...)...).Error
		}
		for name, refused := range map[string]error{
			"one already released":   insert(", status, answered_at", "1, 'released', now()"),
			"one already on its way": insert(", status, answered_at, destination_address", "1, 'sending', now(), 'T'"),
			"one already answered":   insert(", answered_at", "1, now()"),
		} {
			testutil.RequireRefusal(t, refused, "23514", "payment_hold_opens_waiting", "open "+name)
		}
		testutil.RequireRefusal(t, insert("", "0"), "23514", "ck_payment_holds_amount", "hold nothing")
		testutil.RequireRefusal(t, insert(", destination_address", "1, 'T'"), "23514", "ck_payment_holds_destination",
			"name a destination nobody asked for")
		if err := insert("", "1"); err != nil {
			t.Fatal(err)
		}
		testutil.RequireRefusal(t, insert("", "1"), "23505", "uq_payment_holds_credit", "hold one credit twice")

		change := func(set string, args ...any) error { return db.Exec(`UPDATE payment_holds SET `+set, args...).Error }
		testutil.RequireRefusal(t, change("chain_transaction_id = ?", other), "55000", "payment_hold_keeps_its_payment",
			"move the hold to another payment")
		testutil.RequireRefusal(t, change("status = 'released'"), "23514", "ck_payment_holds_answered",
			"release with no answer")
		testutil.RequireRefusal(t, change("status = 'returned', destination_address = 'T', answered_at = now()"), "55000",
			"payment_hold_status_moves", "return with no send")
		if err := change("amount = 2"); err != nil {
			t.Fatal(err)
		}
		if err := change("status = 'released', answered_at = clock_timestamp()"); err != nil {
			t.Fatal(err)
		}
		testutil.RequireRefusal(t, change("status = 'waiting'"), "55000", "payment_hold_status_moves", "ask again")
		testutil.RequireRefusal(t, change("amount = 3"), "55000", "payment_hold_status_moves", "change a released hold")
		testutil.RequireRefusal(t, db.Exec(`DELETE FROM payment_holds`).Error, "42501", "permission denied", "erase a hold")
	})
}

// Starting a network over deletes its addresses, and each asks payment_holds by the wallet's foreign key: an index of
// the open holds alone cannot answer it, and every network's holds were read once per address.
func TestAWalletsForeignKeyReadsThePaymentHoldsByIndex(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	var indexed bool
	if err := db.Raw(`
		SELECT EXISTS (SELECT 1 FROM pg_index AS index
		                WHERE index.indrelid = reference.conrelid AND index.indkey[0] = reference.conkey[1]
		                  AND index.indpred IS NULL)
		  FROM pg_constraint AS reference WHERE reference.conname = 'fk_payment_holds_wallet'`).
		Row().Scan(&indexed); err != nil {
		t.Fatal(err)
	}
	if !indexed {
		t.Fatal("no whole index of payment_holds starts with the wallet its foreign key asks by")
	}
}
