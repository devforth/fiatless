package xrploutbound

import (
	"context"
	"testing"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The treasury read for its reserve is its custody too: its whole balance at the validated ledger.
func TestAReserveReadingRecordsTheTreasurysCustody(t *testing.T) {
	f := newFixture(t)
	node := &reserveNode{balance: 311_999_890}
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime)
		if err != nil {
			t.Fatal(err)
		}
		observer, err := NewReserveObserver(store, node, treasuryAddress, []uuid.UUID{f.blockchainID})
		if err != nil {
			t.Fatal(err)
		}
		if err := observer.Refresh(context.Background()); err != nil {
			t.Fatalf("read the treasury: %v", err)
		}
	})
	if got := f.scalar(t, `
		SELECT position || '/' || trim_scale(treasury_balance) || '/' || source || '/' || (block_hash IS NULL)
		  FROM treasury_custody WHERE blockchain_id = ? AND chain_asset_id = ?`,
		f.blockchainID, f.assetID); got != "901/311.99989/node/true" {
		t.Fatalf("custody = %s, want 901/311.99989/node/true", got)
	}
}
