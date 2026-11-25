package repositories_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"fiatless/internal/confirmationworker"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// The scanner's rewind of one transaction, as rewindTransactions does it, safe to run off the test goroutine.
func rewindAsTheScanner(db *gorm.DB, processor *confirmationworker.Processor, transactionID uuid.UUID) error {
	return db.Transaction(func(tx *gorm.DB) error {
		var now time.Time
		if err := tx.Raw(`SELECT clock_timestamp()`).Scan(&now).Error; err != nil {
			return err
		}
		if err := tx.Exec(`
			UPDATE chain_transactions
			   SET state = 'reverted', inclusion_block_id = NULL, inclusion_position = NULL,
			       inclusion_block_hash = NULL, current_confirmation_count = 0,
			       remaining_confirmation_count = required_confirmation_count, progress_percent = 0,
			       required_position = NULL, processed_position = NULL, confirmation_calculated_at = ?,
			       scanner_stale = true, scanner_lag = NULL, reverted_at = ?, updated_at = ?
			 WHERE id = ?`, now, now, now, transactionID).Error; err != nil {
			return err
		}
		if err := processor.ReverseReorgTx(context.Background(), tx, transactionID, now.UTC()); err != nil {
			return err
		}
		return tx.Model(&models.ChainEvent{}).Where("chain_transaction_id = ?", transactionID).
			Updates(map[string]any{"status": models.ChainEventStatusOrphaned,
				"finality": models.ChainFinalityProvisional, "updated_at": now}).Error
	})
}

// A case resolution locks a reorg freeze's accounts in id order. The scanner freezing a token sweep leg's two
// accounts must take them in that order too: principal first deadlocks with it, and the rewind fails.
func TestASweepReorgFreezeLocksItsAccountsInTheThawsOrder(t *testing.T) {
	t.Parallel()
	fixture := newTwoLegSigningFixture(t)
	settleTwoLegGasTopUp(t, fixture)
	// The swept token's account sorts after the native one, the order a principal-first freeze reverses.
	token := models.ProjectAssetAccount{
		ID: uuid.MustParse("ffffffff-ffff-4fff-bfff-ffffffffffff"), BlockchainID: fixture.asset.BlockchainID,
		ChainAssetID: fixture.asset.TokenAssetID, Status: models.ProjectAssetAccountStatusActive,
		Metadata: datatypes.JSON([]byte(`{"test":true}`)),
	}
	if err := fixture.db.Omit(clause.Associations).Create(&token).Error; err != nil {
		t.Fatalf("open the token's account: %v", err)
	}
	var native struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	if err := fixture.db.Raw(`SELECT id FROM project_asset_accounts WHERE chain_asset_id = ?`,
		fixture.asset.NativeAssetID).Scan(&native).Error; err != nil || native.ID == uuid.Nil {
		t.Fatalf("load the native account: %v", err)
	}
	topUp := topUpTransaction(t, fixture)
	processor, err := confirmationworker.NewProcessor(fixture.db, "reorg-lock-order-scanner")
	if err != nil {
		t.Fatal(err)
	}

	// The resolution's first lock, held open: the lower account.
	resolution := fixture.db.Begin()
	defer resolution.Rollback()
	if err := resolution.Exec(`SET LOCAL lock_timeout = '20s'`).Error; err != nil {
		t.Fatal(err)
	}
	if err := resolution.Exec(`SELECT id FROM project_asset_accounts WHERE id = ? FOR UPDATE`,
		native.ID).Error; err != nil {
		t.Fatalf("lock the native account: %v", err)
	}
	rewound := make(chan error, 1)
	go func() { rewound <- rewindAsTheScanner(fixture.db, processor, topUp) }()
	waitForLockWaiter(t, fixture.db)

	// Its second: the token's. Waiting on a freeze that already holds it is the deadlock.
	second := resolution.Exec(`SELECT id FROM project_asset_accounts WHERE id = ? FOR UPDATE`, token.ID).Error
	committed := resolution.Commit().Error
	if rewindErr := <-rewound; second != nil || committed != nil || rewindErr != nil {
		t.Fatalf("the resolution's second lock = %v, its commit = %v, the rewind = %v; want neither to lose",
			second, committed, rewindErr)
	}
	if frozen := sweepScalar(t, fixture.db, `SELECT count(*) FROM project_asset_accounts
		WHERE id IN (?, ?) AND status = 'frozen'`, native.ID, token.ID); frozen != 2 {
		t.Fatalf("%d of the leg's two accounts frozen, want both fenced", frozen)
	}
}

// The gas top-up leg's transaction, which a reorg takes in these tests.
func topUpTransaction(t *testing.T, fixture twoLegSigningFixture) uuid.UUID {
	t.Helper()
	var row struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	if err := fixture.db.Raw(`
		SELECT landed.id
		  FROM evm_sweep_leg_executions AS execution
		  JOIN evm_sweep_signed_transaction_intents AS intent ON intent.evm_sweep_leg_execution_id = execution.id
		  JOIN chain_transactions AS landed
		    ON landed.blockchain_id = execution.blockchain_id AND landed.tx_hash = intent.tx_hash
		 WHERE execution.evm_sweep_item_id = ? AND execution.kind = 'gas_top_up'`, fixture.item.ID).
		Scan(&row).Error; err != nil || row.ID == uuid.Nil {
		t.Fatalf("load the top-up's transaction: %s %v", row.ID, err)
	}
	return row.ID
}

// The freeze fences both of the leg's accounts or none: a swept token with no account refuses the rewind whole.
func TestASweepReorgFreezeRefusesALegWithAMissingAccount(t *testing.T) {
	t.Parallel()
	fixture := newTwoLegSigningFixture(t)
	settleTwoLegGasTopUp(t, fixture)
	processor, err := confirmationworker.NewProcessor(fixture.db, "reorg-lock-order-scanner")
	if err != nil {
		t.Fatal(err)
	}
	err = rewindAsTheScanner(fixture.db, processor, topUpTransaction(t, fixture))
	if err == nil || !strings.Contains(err.Error(), "cannot fence a missing project asset account") {
		t.Fatalf("the rewind of a leg whose token has no account = %v, want the missing account refused", err)
	}
}
