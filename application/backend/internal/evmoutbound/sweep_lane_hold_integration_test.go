package evmoutbound

import (
	"context"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func waitForDatabaseLockWait(t *testing.T, db *gorm.DB, queryFragment string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var waiting bool
		if err := db.Raw(`
			SELECT EXISTS (
				SELECT 1
				  FROM pg_stat_activity
				 WHERE datname = current_database()
				   AND pid <> pg_backend_pid()
				   AND state = 'active'
				   AND wait_event_type = 'Lock'
				   AND query LIKE ?
			)
		`, "%"+queryFragment+"%").Scan(&waiting).Error; err != nil {
			t.Fatalf("inspect database lock waiter: %v", err)
		}
		if waiting {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("database query containing %q did not wait on a lock", queryFragment)
}

func TestPrepareSignedAttemptOwnLaneKeepsCheckpointLockAheadOfAccounts(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1")
	fundPreparationAccount(t, fixture, fixture.tokenAssetID, "10")
	nativeAccountID := fundPreparationAccount(t, fixture, fixture.nativeAssetID, "1")
	execution := claimPreparationWithdrawal(t, fixture, withdrawalID, 2*time.Minute)
	var ownLaneCount int64
	if err := fixture.db.Table("active_evm_address_lanes").
		Where("blockchain_id = ? AND address = ? AND owner_kind = 'withdrawal' AND owner_id = ?",
			fixture.blockchainID, fixture.signerAddress, withdrawalID).
		Count(&ownLaneCount).Error; err != nil {
		t.Fatal(err)
	}
	if ownLaneCount != 1 {
		t.Fatalf("own withdrawal lane count = %d, want 1", ownLaneCount)
	}

	accountHolder := fixture.db.Begin()
	if accountHolder.Error != nil {
		t.Fatal(accountHolder.Error)
	}
	t.Cleanup(func() { _ = accountHolder.Rollback().Error })
	var lockedAccount struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	if err := accountHolder.Raw(
		"SELECT id FROM project_asset_accounts WHERE id = ? FOR UPDATE", nativeAccountID,
	).Scan(&lockedAccount).Error; err != nil || lockedAccount.ID != nativeAccountID {
		t.Fatalf("hold native account lock: id=%s err=%v", lockedAccount.ID, err)
	}

	type preparationResult struct {
		attempt PreparedSignedAttempt
		err     error
	}
	prepareDone := make(chan preparationResult, 1)
	signer := testWallet(t, strings.Repeat("1", 64))
	go func() {
		attempt, err := fixture.store.PrepareSignedAttempt(
			context.Background(), execution.Lease,
			signer,
			SignedAttemptEstimate{
				ObservedPendingNonce: 0, GasLimit: 65_000,
				MaxPriorityFeePerGas: big.NewInt(1), MaxFeePerGas: big.NewInt(2),
				ProviderID: preparationProviderID,
			},
		)
		prepareDone <- preparationResult{attempt: attempt, err: err}
	}()
	waitForDatabaseLockWait(t, fixture.db, "project_asset_accounts")

	// The lock the scanner's reorg fence and rewind take before it reverses postings on these accounts.
	checkpointUpdateDone := make(chan error, 1)
	go func() {
		checkpointUpdateDone <- fixture.db.Transaction(func(rewind *gorm.DB) error {
			return rewind.Exec(`
				/* sweep-lane-checkpoint-lock-order */
				SELECT id FROM chain_sync_checkpoints
				 WHERE blockchain_id = ? AND stream = 'live:evm:canonical:v1'
				 FOR UPDATE
			`, fixture.blockchainID).Error
		})
	}()
	waitForDatabaseLockWait(t, fixture.db, "sweep-lane-checkpoint-lock-order")
	if err := accountHolder.Rollback().Error; err != nil {
		t.Fatalf("release native account lock: %v", err)
	}

	var result preparationResult
	select {
	case result = <-prepareDone:
	case <-time.After(5 * time.Second):
		t.Fatal("own-lane preparation did not finish after the account lock was released")
	}
	if result.err != nil || result.attempt.BroadcastAttemptID == uuid.Nil {
		t.Fatalf("own-lane preparation = attempt:%#v err:%v", result.attempt, result.err)
	}
	select {
	case err := <-checkpointUpdateDone:
		if err != nil {
			t.Fatalf("checkpoint update after preparation: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("checkpoint update did not finish after preparation released its shared lock")
	}
}
