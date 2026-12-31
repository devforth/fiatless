package opstest

import (
	"fmt"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// PaidByHandAtItsClaim records a person's transfer that pays the payout and has its incident named inside the payout's
// next claim: after the claim asked whether the payout is held, before the signing guard asks again.
func PaidByHandAtItsClaim(t *testing.T, db *gorm.DB, payout uuid.UUID, txHash string, position, fee int64) {
	t.Helper()
	paying := testutil.RecordPaymentByHand(t, db, payout, txHash, position, fee, 0)
	var network struct {
		ID       uuid.UUID `gorm:"column:id"`
		Treasury string    `gorm:"column:treasury"`
	}
	if err := db.Raw(`SELECT signer.blockchain_id AS id, signer.main_address AS treasury
		  FROM withdrawals AS payout JOIN chain_signer_bindings AS signer ON signer.blockchain_id = payout.blockchain_id
		 WHERE payout.id = ?`, payout).Scan(&network).Error; err != nil {
		t.Fatal(err)
	}
	testutil.SeedCustodyRoot(t, db, uuid.New(), network.ID, network.Treasury)
	testutil.MustExec(t, db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
		SELECT gen_random_uuid(), ?, id, 0, 'm/0' FROM wallet_meta WHERE blockchain_id = ?
		    ON CONFLICT DO NOTHING`, network.Treasury, network.ID)
	testutil.MustExec(t, db, fmt.Sprintf(`
		CREATE FUNCTION test_name_the_outflow() RETURNS trigger
		LANGUAGE plpgsql SECURITY DEFINER SET search_path = public AS $$
		BEGIN
			INSERT INTO treasury_incidents (blockchain_id, chain_transaction_id, wallet_id, chain_asset_id, amount, kind)
			SELECT NEW.blockchain_id, '%s', wallet.id, NEW.chain_asset_id, -NEW.amount, 'outside_outflow'
			  FROM wallets AS wallet WHERE wallet.address = '%s';
			RETURN NULL;
		END $$`, paying, network.Treasury))
	testutil.MustExec(t, db, fmt.Sprintf(`
		CREATE TRIGGER test_name_the_outflow AFTER UPDATE ON withdrawals FOR EACH ROW
		WHEN (NEW.id = '%s' AND OLD.status = 'queued' AND NEW.status <> 'queued')
		EXECUTE FUNCTION test_name_the_outflow()`, payout))
}

// RequireWaitsForAPerson requires the payout in this state (status/attempts/last_error/intents/active holds), held, and
// the merchant told that a person has to act.
func RequireWaitsForAPerson(t *testing.T, db *gorm.DB, payout uuid.UUID, want string) {
	t.Helper()
	var read struct {
		Network uuid.UUID `gorm:"column:blockchain_id"`
		State   string    `gorm:"column:state"`
		Held    bool      `gorm:"column:held"`
	}
	if err := db.Raw(`
		SELECT blockchain_id, public.payout_repeats_outflow(id) AS held,
		       concat_ws('/', status, attempt_count, COALESCE(last_error, '-'),
		           (SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = payout.id),
		           (SELECT count(*) FROM withdrawal_reservations
		             WHERE withdrawal_id = payout.id AND status = 'active')) AS state
		  FROM withdrawals AS payout WHERE id = ?`, payout).Scan(&read).Error; err != nil {
		t.Fatal(err)
	}
	if read.State != want || !read.Held {
		t.Fatalf("the payout is %s, held %v; want %s and held", read.State, read.Held, want)
	}
	store, err := repositories.NewSQLExternalAPIStore(db, []uuid.UUID{read.Network}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	record, err := store.GetWithdrawal(t.Context(), payout)
	if err != nil {
		t.Fatal(err)
	}
	if record.WaitingReason == nil || string(*record.WaitingReason) != "needs_operator" {
		t.Fatalf("the merchant reads waiting_reason %v, want needs_operator", record.WaitingReason)
	}
}
