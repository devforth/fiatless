package confirmationworker_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical/canonicaltest"
	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

// No status closes an account: the status CHECK refuses one created closed, and the status guard one closed later.
func TestALedgerAccountCannotBeClosed(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	account := testutil.CreateOutboundAccount(t, db, fixture, fixture.NativeAssetID)
	insert := func(status string) error {
		return db.Exec(`
			INSERT INTO ledger_accounts (
				id, blockchain_id, chain_asset_id,
				status, status_reason_code, metadata
			) VALUES (?, ?, ?, ?, 'closure-test', '{}'::jsonb)
		`, uuid.New(), fixture.BlockchainID, fixture.TokenAssetID, status).Error
	}
	var refused *pgconn.PgError
	if err := insert("closed"); !errors.As(err, &refused) || refused.Code != "23514" ||
		refused.ConstraintName != "ck_ledger_accounts_status" {
		t.Fatalf("create a closed ledger account: %v, want the status CHECK", err)
	}
	if err := insert("frozen"); err != nil {
		t.Fatalf("the same account created frozen: %v", err)
	}

	assertLedgerAccountClosureRejected(t, db, account.ID, "active")
	transitionLedgerAccount(t, db, account.ID, "active", "frozen")
	assertLedgerAccountClosureRejected(t, db, account.ID, "frozen")
	transitionLedgerAccount(t, db, account.ID, "frozen", "active")
}

func TestDepositReorgPostingRemainsAppendableAfterZeroBalanceClosureIsRejected(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	network := canonicaltest.NewNetwork(t, db, "zero-balance-close-reorg")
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
		t.Fatalf("write close/reorg deposit: %v", err)
	}
	processor, err := confirmationworker.NewProcessor(db, "zero-balance-close-reorg")
	if err != nil {
		t.Fatal(err)
	}
	if err := processor.ProcessNext(t.Context(), network.BlockchainID, confirmationTestStream); err != nil {
		t.Fatalf("confirm close/reorg deposit: %v", err)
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
		AuditEventID: &auditID, CreatedBy: "zero-balance-close-reorg",
		EffectiveAt: now, CreatedAt: now,
	}
	if err := db.Omit("Associations").Create(&posting).Error; err != nil {
		t.Fatalf("spend deposit account to zero: %v", err)
	}
	assertLedgerAccountBalance(t, db, account.ID, "0")
	assertLedgerAccountClosureRejected(t, db, account.ID, "active")

	reverseRepeatedReorgDeposit(t, db, processor, network, transaction.ID, now.Add(time.Microsecond))
	assertLedgerAccountBalance(t, db, account.ID, "-2")
	var state struct {
		Status    string `gorm:"column:status"`
		Reversals int64  `gorm:"column:reversals"`
	}
	if err := db.Raw(`
		SELECT account.status,
		       (SELECT count(*)
		          FROM ledger_postings AS reversal
		          JOIN ledger_postings AS root
		            ON root.id = reversal.reverses_posting_id
		         WHERE root.chain_effect_id IS NOT NULL
		           AND root.ledger_account_id = account.id
		           AND reversal.source_type = 'reversal') AS reversals
		  FROM ledger_accounts AS account
		 WHERE account.id = ?
	`, account.ID).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	if state.Status != "active" || state.Reversals != 1 {
		t.Fatalf("post-reorg zero-balance account = status:%s reversals:%d, want active/1", state.Status, state.Reversals)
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

func assertLedgerAccountClosureRejected(
	t *testing.T,
	db *gorm.DB,
	accountID any,
	wantStatus string,
) {
	t.Helper()
	err := db.Exec(`
		UPDATE ledger_accounts
		   SET status = 'closed', lock_version = lock_version + 1,
		       updated_at = CURRENT_TIMESTAMP
		 WHERE id = ? AND status = ?
	`, accountID, wantStatus).Error
	var refused *pgconn.PgError
	guarded := errors.As(err, &refused) && refused.Code == "23514" &&
		(strings.Contains(refused.Message, "invalid ledger account status transition") ||
			refused.ConstraintName == "ck_ledger_accounts_status")
	if !guarded {
		t.Fatalf("close %s ledger account: %v, want the status guard or the status CHECK", wantStatus, err)
	}
	var state struct {
		Status      string `gorm:"column:status"`
		LockVersion int64  `gorm:"column:lock_version"`
	}
	if err := db.Model(&models.LedgerAccount{}).
		Select("status, lock_version").Where("id = ?", accountID).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	if state.Status != wantStatus {
		t.Fatalf("account status after rejected closure = %s, want %s", state.Status, wantStatus)
	}
}

func transitionLedgerAccount(
	t *testing.T,
	db *gorm.DB,
	accountID any,
	from, to string,
) {
	t.Helper()
	var reason any
	if to != "active" {
		reason = "closure-test-" + to
	}
	result := db.Exec(`
		UPDATE ledger_accounts
		   SET status = ?, status_reason_code = ?, lock_version = lock_version + 1,
		       updated_at = CURRENT_TIMESTAMP
		 WHERE id = ? AND status = ?
	`, to, reason, accountID, from)
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("transition ledger account %s -> %s: rows=%d err=%v", from, to, result.RowsAffected, result.Error)
	}
}
