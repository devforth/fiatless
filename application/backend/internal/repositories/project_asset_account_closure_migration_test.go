package repositories_test

import (
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/confirmationworker"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func TestProjectAssetAccountClosureIsDisabledInV1(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	account := createOutboundAccount(t, db, fixture, fixture.NativeAssetID)
	err := db.Exec(`
		INSERT INTO project_asset_accounts (
			id, project_id, blockchain_id, chain_asset_id,
			status, status_reason_code, metadata
		) VALUES (?, ?, ?, ?, 'closed', 'invalid-v1-seed', '{}'::jsonb)
	`, uuid.New(), outboundDefaultProjectID, fixture.BlockchainID, fixture.TokenAssetID).Error
	if err == nil || !strings.Contains(err.Error(), "project asset account closure is disabled in v1") {
		t.Fatalf("create closed project asset account under migration 17: %v", err)
	}

	assertProjectAssetAccountClosureRejected(t, db, account.ID, "active")
	transitionProjectAssetAccount(t, db, account.ID, "active", "frozen")
	assertProjectAssetAccountClosureRejected(t, db, account.ID, "frozen")
	transitionProjectAssetAccount(t, db, account.ID, "frozen", "active")

	// A fourth assertion used to sit here: that a PRE-EXISTING closed account is
	// immutable. It could only be written by seeding a closed row on the pre-17
	// schema, where closure was still allowed, and then re-applying 17.
	//
	// On the v1 baseline there is no such moment. Every arm above proves a closed
	// account cannot come into existence at all — not by insert, not from active,
	// not from frozen — so there is nothing for the immutability guard to guard, and
	// any test of it would have to manufacture a state the schema refuses. The guard
	// itself is left in place: it costs nothing and it is the right behaviour if a
	// later version ever admits closure.
}

func TestDepositReorgPostingRemainsAppendableAfterZeroBalanceClosureIsRejected(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	network := newCanonicalWriterNetwork(t, db, "zero-balance-close-reorg")
	projectID := defaultExternalProjectID
	controlled := "0x" + strings.Repeat("ca", 20)
	uncontrolled := "0x" + strings.Repeat("cb", 20)
	network.seedWallet(t, projectID, controlled, true)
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
	if err := db.First(&account, "project_id = ? AND chain_asset_id = ?", projectID, network.assetID).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	auditID := createOutboundAudit(t, db, "zero-balance-before-reorg")
	spent := ledger.MustParseExactAmount("2")
	posting := models.ProjectAssetPosting{
		ID: uuid.New(), ProjectAssetAccountID: account.ID,
		ProjectID: projectID, BlockchainID: network.blockchainID, ChainAssetID: network.assetID,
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
	if err == nil || !strings.Contains(err.Error(), "project asset account closure is disabled in v1") {
		t.Fatalf("close %s project asset account: %v", wantStatus, err)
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
		reason = "migration-17-test-" + to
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
