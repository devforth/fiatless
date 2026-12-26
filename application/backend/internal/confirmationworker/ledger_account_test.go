package confirmationworker_test

import (
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical/canonicaltest"
	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Postings name their account by id: it is never deleted, and never becomes another asset's.
func TestALedgerAccountKeepsItsRowAndItsIdentity(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	account := testutil.CreateOutboundAccount(t, db, fixture, fixture.NativeAssetID)
	for _, write := range []struct{ statement, code, refusal string }{
		{`DELETE FROM ledger_accounts WHERE id = ?`, "55000", "ledger accounts cannot be deleted"},
		{`UPDATE ledger_accounts SET id = gen_random_uuid() WHERE id = ?`, "55000", "ledger account identity is immutable"},
		{`UPDATE ledger_accounts SET blockchain_id = gen_random_uuid() WHERE id = ?`, "55000", "ledger account identity is immutable"},
		{`UPDATE ledger_accounts SET chain_asset_id = gen_random_uuid() WHERE id = ?`, "55000", "ledger account identity is immutable"},
		{`UPDATE ledger_accounts SET created_at = created_at - interval '1 day' WHERE id = ?`, "55000", "ledger account identity is immutable"},
	} {
		testutil.RequireRefusal(t, db.Exec(write.statement, account.ID).Error, write.code, write.refusal, write.statement)
	}
}

// A deposit a reorg takes after its money was spent leaves the account in debt: nothing refuses the reversal.
func TestAReorgReversalPostsToAnAccountSpentToZero(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	network := canonicaltest.NewNetwork(t, db, "zero-balance-reorg")
	controlled := "0x" + strings.Repeat("ca", 20)
	uncontrolled := "0x" + strings.Repeat("cb", 20)
	network.SeedWallet(t, controlled, true)
	seedConfirmationCheckpoint(t, network, 114, 114)

	writer, err := canonical.NewWriter(
		db, canonical.WithAddressMode(network.BlockchainID, canonical.AddressCaseInsensitive),
	)
	if err != nil {
		t.Fatal(err)
	}
	batch := network.TransferBatch(t, "7a", 1, uncontrolled, controlled, "2000000000000000000")
	if _, err := writer.Write(t.Context(), batch); err != nil {
		t.Fatalf("write deposit: %v", err)
	}
	processor, err := confirmationworker.NewProcessor(db, "zero-balance-reorg")
	if err != nil {
		t.Fatal(err)
	}
	if err := processor.ProcessNext(t.Context(), network.BlockchainID, confirmationTestStream); err != nil {
		t.Fatalf("confirm deposit: %v", err)
	}
	transaction := loadRepeatedReorgTransaction(t, db, network.BlockchainID, batch.Transactions[0].TxHash)

	var account models.LedgerAccount
	if err := db.First(&account, "chain_asset_id = ?", network.AssetID).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	auditID := testutil.CreateOutboundAudit(t, db, "zero-balance-before-reorg")
	spent := testutil.MustParseExactAmount("2")
	posting := models.LedgerPosting{
		ID: uuid.New(), LedgerAccountID: account.ID,
		BlockchainID: network.BlockchainID, ChainAssetID: network.AssetID,
		Direction: models.LedgerPostingDirectionDebit, Amount: spent,
		Role: models.LedgerPostingRoleAdjustment, SourceType: models.LedgerPostingSourceOperatorAdjustment,
		AuditEventID: &auditID, CreatedBy: "zero-balance-reorg",
		EffectiveAt: now, CreatedAt: now,
	}
	if err := db.Omit("Associations").Create(&posting).Error; err != nil {
		t.Fatalf("spend deposit account to zero: %v", err)
	}
	assertLedgerAccountBalance(t, db, account.ID, "0")

	reverseRepeatedReorgDeposit(t, db, processor, network, transaction.ID, now.Add(time.Microsecond))
	assertLedgerAccountBalance(t, db, account.ID, "-2")
	var reversals int64
	if err := db.Raw(`
		SELECT count(*)
		  FROM ledger_postings AS reversal
		  JOIN ledger_postings AS root ON root.id = reversal.reverses_posting_id
		 WHERE root.chain_effect_id IS NOT NULL AND root.ledger_account_id = ?
		   AND reversal.source_type = 'reversal'`, account.ID).Scan(&reversals).Error; err != nil {
		t.Fatal(err)
	}
	if reversals != 1 {
		t.Fatalf("the reorg wrote %d reversals of the deposit, want 1", reversals)
	}
}

func assertLedgerAccountBalance(t *testing.T, db *gorm.DB, accountID any, want string) {
	t.Helper()
	var balance string
	if err := db.Raw(`
		SELECT COALESCE(SUM(CASE WHEN direction = 'credit' THEN amount ELSE -amount END), 0)::text
		  FROM ledger_postings
		 WHERE ledger_account_id = ?
	`, accountID).Scan(&balance).Error; err != nil {
		t.Fatal(err)
	}
	if balance != want {
		t.Fatalf("ledger account balance = %s, want %s", balance, want)
	}
}
