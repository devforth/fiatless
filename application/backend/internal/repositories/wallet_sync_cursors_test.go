package repositories_test

import (
	"context"
	"testing"

	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func TestWalletSyncCursorGetOrCreate(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	repos := repositories.NewRepositories(db)
	ctx := context.Background()
	tokenID, blockchainID := seedTokenFK(t, db)

	contract := "0xcontract"
	key := func(contract *string) *models.WalletSyncCursor {
		return &models.WalletSyncCursor{
			Provider:      "etherscan_v2",
			Stream:        "evm_tokentx",
			BlockchainID:  blockchainID,
			WalletAddress: "0xWallet",
			TokenID:       &tokenID,
			TokenContract: contract,
		}
	}

	created, err := repos.WalletSyncCursor.GetOrCreate(ctx, key(&contract))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if created.ID == uuid.Nil {
		t.Fatal("created cursor has no id")
	}

	again, err := repos.WalletSyncCursor.GetOrCreate(ctx, key(&contract))
	if err != nil {
		t.Fatalf("get existing: %v", err)
	}
	if again.ID != created.ID {
		t.Fatalf("same key returned different rows: %s vs %s", again.ID, created.ID)
	}

	// A NULL contract (native stream) is a distinct cursor from a token one.
	native, err := repos.WalletSyncCursor.GetOrCreate(ctx, key(nil))
	if err != nil {
		t.Fatalf("create native: %v", err)
	}
	if native.ID == created.ID {
		t.Fatal("nil contract must not collide with token contract cursor")
	}
	nativeAgain, err := repos.WalletSyncCursor.GetOrCreate(ctx, key(nil))
	if err != nil {
		t.Fatalf("get native: %v", err)
	}
	if nativeAgain.ID != native.ID {
		t.Fatalf("native cursor not stable: %s vs %s", nativeAgain.ID, native.ID)
	}
}

func TestWalletSyncCursorProgressAndErrors(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	repos := repositories.NewRepositories(db)
	ctx := context.Background()
	_, blockchainID := seedTokenFK(t, db)

	cur, err := repos.WalletSyncCursor.GetOrCreate(ctx, &models.WalletSyncCursor{
		Provider:      "etherscan_v2",
		Stream:        "evm_txlist",
		BlockchainID:  blockchainID,
		WalletAddress: "0xWallet",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	// An error lands on the row without inventing progress.
	if err := repos.WalletSyncCursor.RecordError(ctx, cur.ID, "rate limited"); err != nil {
		t.Fatalf("record error: %v", err)
	}
	reloaded := reload(t, db, cur.ID)
	if reloaded.LastError == nil || *reloaded.LastError != "rate limited" {
		t.Fatalf("last_error = %v, want rate limited", reloaded.LastError)
	}
	if reloaded.LastSyncedAt != nil || reloaded.LastBlockNumber != nil {
		t.Fatal("error must not touch position or last_synced_at")
	}

	// Progress persists the position, stamps last_synced_at, clears the error.
	block := int64(12345)
	cur.LastBlockNumber = &block
	if err := repos.WalletSyncCursor.SaveProgress(ctx, cur); err != nil {
		t.Fatalf("save progress: %v", err)
	}
	reloaded = reload(t, db, cur.ID)
	if reloaded.LastBlockNumber == nil || *reloaded.LastBlockNumber != block {
		t.Fatalf("last_block_number = %v, want %d", reloaded.LastBlockNumber, block)
	}
	if reloaded.LastSyncedAt == nil {
		t.Fatal("last_synced_at not stamped")
	}
	if reloaded.LastError != nil {
		t.Fatalf("last_error not cleared: %q", *reloaded.LastError)
	}

	// A later error keeps the good position visible.
	if err := repos.WalletSyncCursor.RecordError(ctx, cur.ID, "boom"); err != nil {
		t.Fatalf("record error: %v", err)
	}
	reloaded = reload(t, db, cur.ID)
	if reloaded.LastBlockNumber == nil || *reloaded.LastBlockNumber != block {
		t.Fatal("error overwrote the cursor position")
	}
	if reloaded.LastError == nil || *reloaded.LastError != "boom" {
		t.Fatalf("last_error = %v, want boom", reloaded.LastError)
	}

	list, err := repos.WalletSyncCursor.ListByBlockchain(ctx, blockchainID)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 1 || list[0].ID != cur.ID {
		t.Fatalf("list returned %d rows", len(list))
	}
}

func reload(t *testing.T, db *gorm.DB, id uuid.UUID) models.WalletSyncCursor {
	t.Helper()
	var out models.WalletSyncCursor
	if err := db.First(&out, "id = ?", id).Error; err != nil {
		t.Fatalf("reload cursor: %v", err)
	}
	return out
}
