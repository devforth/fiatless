package schemaupgrade

import (
	"testing"

	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
)

// Storing a verdict locks nothing of its transaction: a key check's lock on the row waited for a claim holding it, which
// waited for the posting account the storing worker held (deadlock detected).
func TestAVerdictIsStoredWhileAClaimHoldsItsTransaction(t *testing.T) {
	f := seedPaymentFixture(t, "tron", "2b6653dc", "TOwnSpendClaimTreasury00000000001", "TOwnSpendClaimDeposit000000000001")
	paid := f.transfer(t, f.depositAddress, "5", "TOwnSpendClaimOutsider00000000001")
	claim := f.db.Begin()
	t.Cleanup(func() { claim.Rollback() })
	mustExec(t, claim, `SELECT id FROM chain_transactions WHERE id = ? FOR UPDATE`, paid.transactionID)
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`SET LOCAL lock_timeout = '2s'`).Error; err != nil {
			return err
		}
		return tx.Exec(sqlfrag.JudgeOwnSpends("payment.id = ?"), paid.transactionID).Error
	}); err != nil {
		t.Fatalf("store the verdict while a claim holds the transaction: %v", err)
	}
}
