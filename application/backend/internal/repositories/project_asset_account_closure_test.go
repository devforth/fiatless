package repositories_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/confirmationworker"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

// No status closes an account: the status CHECK refuses one created closed, and the status guard one closed later.
func TestAProjectAssetAccountCannotBeClosed(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	account := createOutboundAccount(t, db, fixture, fixture.NativeAssetID)
	insert := func(status string) error {
		return db.Exec(`
			INSERT INTO project_asset_accounts (
				id, blockchain_id, chain_asset_id,
				status, status_reason_code, metadata
			) VALUES (?, ?, ?, ?, 'closure-test', '{}'::jsonb)
		`, uuid.New(), fixture.BlockchainID, fixture.TokenAssetID, status).Error
	}
	var refused *pgconn.PgError
	if err := insert("closed"); !errors.As(err, &refused) || refused.Code != "23514" ||
		refused.ConstraintName != "project_asset_accounts_status_check" {
		t.Fatalf("create a closed project asset account: %v, want the status CHECK", err)
	}
	if err := insert("frozen"); err != nil {
		t.Fatalf("the same account created frozen: %v", err)
	}

	assertProjectAssetAccountClosureRejected(t, db, account.ID, "active")
	transitionProjectAssetAccount(t, db, account.ID, "active", "frozen")
	assertProjectAssetAccountClosureRejected(t, db, account.ID, "frozen")
	transitionProjectAssetAccount(t, db, account.ID, "frozen", "active")
}

func TestDepositReorgPostingRemainsAppendableAfterZeroBalanceClosureIsRejected(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	network := newCanonicalWriterNetwork(t, db, "zero-balance-close-reorg")
	controlled := "0x" + strings.Repeat("ca", 20)
	uncontrolled := "0x" + strings.Repeat("cb", 20)
	network.seedWallet(t, controlled, true)
	seedConfirmationCheckpoint(t, network, 114, 114)

	writer, err := canonical.NewWriter(
		db, canonical.WithAddressMode(network.blockchainID, canonical.AddressCaseInsensitive),
	)
	if err != nil {
		t.Fatal(err)
	}
	batch := network.transferBatch(t, "7a", 1, uncontrolled, controlled, "2000000000000000000")
	if _, err := writer.Write(t.Context(), batch); err != nil {
		t.Fatalf("write close/reorg deposit: %v", err)
	}
	processor, err := confirmationworker.NewProcessor(db, "zero-balance-close-reorg")
	if err != nil {
		t.Fatal(err)
	}
	if err := processor.ProcessNext(t.Context(), network.blockchainID, confirmationTestStream); err != nil {
		t.Fatalf("confirm close/reorg deposit: %v", err)
	}
	transaction := loadRepeatedReorgTransaction(t, db, network.blockchainID, batch.Transactions[0].TxHash)

	var account models.ProjectAssetAccount
	if err := db.First(&account, "chain_asset_id = ?", network.assetID).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	auditID := createOutboundAudit(t, db, "zero-balance-before-reorg")
	spent := testutil.MustParseExactAmount("2")
	posting := models.ProjectAssetPosting{
		ID: uuid.New(), ProjectAssetAccountID: account.ID,
		BlockchainID: network.blockchainID, ChainAssetID: network.assetID,
		Direction: models.ProjectAssetPostingDirectionDebit, Amount: spent, RawAmount: spent.String(),
		Role: models.ProjectAssetPostingRoleAdjustment, SourceType: models.ProjectAssetPostingSourceOperatorAdjustment,
		AuditEventID: &auditID, CreatedBy: "zero-balance-close-reorg",
		EffectiveAt: now, CreatedAt: now,
	}
	if err := db.Omit("Associations").Create(&posting).Error; err != nil {
		t.Fatalf("spend deposit account to zero: %v", err)
	}
	assertProjectAssetAccountBalance(t, db, account.ID, "0")
	assertProjectAssetAccountClosureRejected(t, db, account.ID, "active")

	reverseRepeatedReorgDeposit(t, db, processor, network, transaction.ID, now.Add(time.Microsecond))
	assertProjectAssetAccountBalance(t, db, account.ID, "-2")
	var state struct {
		Status    string `gorm:"column:status"`
		Reversals int64  `gorm:"column:reversals"`
	}
	if err := db.Raw(`
		SELECT account.status,
		       (SELECT count(*)
		          FROM project_asset_postings AS reversal
		          JOIN project_asset_postings AS root
		            ON root.id = reversal.reverses_posting_id
		         WHERE root.chain_effect_id IS NOT NULL
		           AND root.project_asset_account_id = account.id
		           AND reversal.source_type = 'reversal') AS reversals
		  FROM project_asset_accounts AS account
		 WHERE account.id = ?
	`, account.ID).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	if state.Status != "active" || state.Reversals != 1 {
		t.Fatalf("post-reorg zero-balance account = status:%s reversals:%d, want active/1", state.Status, state.Reversals)
	}
}

func assertProjectAssetAccountBalance(t *testing.T, db *gorm.DB, accountID any, want string) {
	t.Helper()
	var balance string
	if err := db.Raw(`
		SELECT COALESCE(SUM(CASE WHEN direction = 'credit' THEN amount ELSE -amount END), 0)::text
		  FROM project_asset_postings
		 WHERE project_asset_account_id = ?
	`, accountID).Scan(&balance).Error; err != nil {
		t.Fatal(err)
	}
	if balance != want {
		t.Fatalf("project asset account balance = %s, want %s", balance, want)
	}
}

func assertProjectAssetAccountClosureRejected(
	t *testing.T,
	db *gorm.DB,
	accountID any,
	wantStatus string,
) {
	t.Helper()
	err := db.Exec(`
		UPDATE project_asset_accounts
		   SET status = 'closed', lock_version = lock_version + 1,
		       updated_at = CURRENT_TIMESTAMP
		 WHERE id = ? AND status = ?
	`, accountID, wantStatus).Error
	var refused *pgconn.PgError
	guarded := errors.As(err, &refused) && refused.Code == "23514" &&
		(strings.Contains(refused.Message, "invalid project asset account status transition") ||
			refused.ConstraintName == "project_asset_accounts_status_check")
	if !guarded {
		t.Fatalf("close %s project asset account: %v, want the status guard or the status CHECK", wantStatus, err)
	}
	var state struct {
		Status      string `gorm:"column:status"`
		LockVersion int64  `gorm:"column:lock_version"`
	}
	if err := db.Model(&models.ProjectAssetAccount{}).
		Select("status, lock_version").Where("id = ?", accountID).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	if state.Status != wantStatus {
		t.Fatalf("account status after rejected closure = %s, want %s", state.Status, wantStatus)
	}
}

func transitionProjectAssetAccount(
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
		UPDATE project_asset_accounts
		   SET status = ?, status_reason_code = ?, lock_version = lock_version + 1,
		       updated_at = CURRENT_TIMESTAMP
		 WHERE id = ? AND status = ?
	`, to, reason, accountID, from)
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("transition project asset account %s -> %s: rows=%d err=%v", from, to, result.RowsAffected, result.Error)
	}
}
