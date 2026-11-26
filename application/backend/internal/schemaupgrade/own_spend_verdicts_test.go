package schemaupgrade

import (
	"slices"
	"strings"
	"testing"

	"gorm.io/gorm"

	"fiatless/internal/sqlfrag"
	"fiatless/internal/testutil"
)

const ownSpendVerdictsVersion = "125_the_own_spend_verdict_is_stored_at_confirmation"

// A foreign key holds writers off the table it references until COMMIT: while the upgrade backfills, a replica of the
// release before keeps writing transactions and assets.
func TestWritersKeepWritingWhileTheUpgradeBackfills(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	// Down to version 124 through every later version: a later one may drop what this down restores.
	mustExec(t, db, testutil.ConcatenatedDownMigrationsFrom(t, 125))
	up := migrationBody(t, ownSpendVerdictsVersion+".up.sql")
	start := strings.Index(up, "WITH judged AS (")
	end := strings.Index(up[max(start, 0):], ";\n")
	if start < 0 || end < 0 {
		t.Fatalf("%s holds no backfill", ownSpendVerdictsVersion)
	}
	upgrade := db.Begin()
	t.Cleanup(func() { upgrade.Rollback() })
	mustExec(t, upgrade, up[:start+end+1])
	if err := db.Transaction(func(writer *gorm.DB) error {
		return writer.Exec(`LOCK TABLE chain_transactions, chain_assets IN ROW EXCLUSIVE MODE NOWAIT`).Error
	}); err != nil {
		t.Errorf("while the upgrade backfills, a writer cannot take chain_transactions and chain_assets: %v", err)
	}
	mustExec(t, upgrade, up[start+end+1:])
	if err := upgrade.Commit().Error; err != nil {
		t.Fatalf("finish the upgrade: %v", err)
	}
}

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

// The upgrade stores each confirmed payment's verdict as its confirmation would have, and none for a payment pending
// or reverted, whose readers ask its transfers.
func TestUpgradingStoresEachConfirmedPaymentsOwnSpendVerdict(t *testing.T) {
	const treasury = "TOwnSpendUpgradeTreasury000000001"
	f := seedPaymentFixture(t, "tron", "2b6653dc", treasury, "TOwnSpendUpgradeDeposit0000000001")
	outside := f.transfer(t, f.depositAddress, "5", "TOwnSpendUpgradeOutsider000000001")
	own := f.transfer(t, f.depositAddress, "2", treasury)
	f.effect(t, "detected", "canonical", "provisional", "balance_delta", f.depositAddress, "1")
	f.effect(t, "reverted", "orphaned", "provisional", "balance_delta", f.depositAddress, "1")

	up := migrationText(t, ownSpendVerdictsVersion+".up.sql")
	start := strings.Index(up, "WITH judged AS (")
	end := strings.Index(up[max(start, 0):], ";\n")
	if start < 0 || end < 0 {
		t.Fatalf("%s holds no backfill", ownSpendVerdictsVersion)
	}
	mustExec(t, f.db, up[start:start+end])

	var stored []string
	if err := f.db.Raw(`SELECT chain_transaction_id::text || ' ' || sent_by_own_wallet::text FROM own_spend_verdicts
	                     WHERE chain_asset_id = ? ORDER BY 1`, f.assetID).Scan(&stored).Error; err != nil {
		t.Fatal(err)
	}
	want := []string{outside.transactionID.String() + " false", own.transactionID.String() + " true"}
	slices.Sort(want)
	if !slices.Equal(stored, want) {
		t.Errorf("after the upgrade, stored verdicts = %q, want only the confirmed payments' %q", stored, want)
	}
}
