package repositories_test

import (
	"testing"

	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A payout's transaction shows its principal leaving; a gas top-up's stays in the install, so it shows no such debit.
func TestAGasTopUpsTransactionShowsNoPayoutDebit(t *testing.T) {
	t.Parallel()
	f := testutil.SeedKindFixture(t)
	topUp, _, err := f.InsertPair(f.Wallet, f.Address)
	if err != nil {
		t.Fatal(err)
	}
	policyID, policyVersion := seedAmountsConfirmationPolicy(t, f.DB, f.Network.BlockchainID)
	transaction := seedAmountsTransaction(t, f.DB, f.Network.BlockchainID, policyID, policyVersion, "0xtopup")
	seedTransactionRole(t, f.DB, f.Network.BlockchainID, transaction, "withdrawal")
	testutil.WithTriggersDisabled(t, f.DB, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			UPDATE withdrawals SET status = 'confirmed', next_attempt_at = NULL, tx_hash = '0xtopup',
			       chain_transaction_id = ?, broadcast_at = now(), completed_at = now(), updated_at = now()
			 WHERE id = ?`, transaction, topUp)
	})
	record, err := repositoriestest.NewExternalStore(t, f.DB, f.Network.BlockchainID).GetTransaction(t.Context(), transaction)
	if err != nil {
		t.Fatal(err)
	}
	if len(record.Amounts) != 0 {
		t.Fatalf("a gas top-up's transaction shows %+v, want no payout's debit", record.Amounts)
	}
}
