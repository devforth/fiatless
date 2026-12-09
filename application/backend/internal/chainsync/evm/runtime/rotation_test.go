package runtime_test

import (
	"context"
	"math/big"
	"testing"
	"time"

	evmruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtime"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// A console change to a running network's count applies from its next block, with no restart: the live task keeps
// writing, and the next transaction takes the new count.
func TestALiveCountChangeAppliesToTheNextTransactionWithoutARestart(t *testing.T) {
	ctx := context.Background()
	db := testutil.NewPostgresDB(t)
	blockchainID := uuid.New()
	fixture := seedRuntimeNetwork(t, db, blockchainID, 1)
	bundle, err := evmruntime.NewBundle(ctx, db, []evmruntime.Network{fixture.network}, testRuntimeConfig())
	if err != nil {
		t.Fatalf("compose canonical EVM runtime: %v", err)
	}
	if err := bundle.Provision(ctx); err != nil {
		t.Fatalf("provision canonical EVM runtime: %v", err)
	}
	const usdt = "0xdac17f958d2ee523a2206206994597c13d831ec7"
	admitToken(t, db, blockchainID, fixture.assetID, usdt)
	count := evmruntime.HeadCount(db, blockchainID)
	if before, err := count(ctx); err != nil || before != 12 {
		t.Fatalf("the source's count before the change = %d (%v), want 12", before, err)
	}
	rotateCountPolicy(t, db, blockchainID, 2, 30)
	if after, err := count(ctx); err != nil || after != 30 {
		t.Fatalf("the source's count after the change = %d (%v), want the changed 30", after, err)
	}

	before := loadRuntimeCheckpoint(t, db, blockchainID)
	holder := seedRuntimeDepositWallet(t, db, blockchainID, fixture.assetID, "holder", 1,
		time.Now().UTC().Add(-time.Minute), 0)
	var holderAddress string
	if err := db.Raw(`SELECT address FROM deposit_wallets WHERE id = ?`, holder).Scan(&holderAddress).Error; err != nil {
		t.Fatal(err)
	}
	transaction, receipt := erc20Transfer(t, 1, common.HexToAddress(usdt), common.HexToAddress(holderAddress),
		big.NewInt(5_000_000))
	fixture.node.exposeTransferBlock(t, uint64(before.NextPosition), transaction, receipt)

	liveTask := bundleTask(t, bundle, "canonical-evm-live-"+blockchainID.String())
	if err := liveTask(ctx); err != nil {
		t.Fatalf("live task after the count change: %v", err)
	}
	if after := loadRuntimeCheckpoint(t, db, blockchainID); after.NextPosition <= before.NextPosition {
		t.Fatalf("checkpoint stayed at %d after the count change", after.NextPosition)
	}
	var captured struct {
		Version int64 `gorm:"column:effective_policy_version"`
		Count   int64 `gorm:"column:required_confirmation_count"`
	}
	if err := db.Raw(`
		SELECT effective_policy_version, required_confirmation_count
		  FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`,
		blockchainID, transaction.Hash().Hex()).Scan(&captured).Error; err != nil {
		t.Fatal(err)
	}
	if captured.Version != 2 || captured.Count != 30 {
		t.Fatalf("the transfer took policy v%d at %d confirmations, want the changed v2 at 30",
			captured.Version, captured.Count)
	}
}

func bundleTask(t *testing.T, bundle *evmruntime.Bundle, name string) func(context.Context) error {
	t.Helper()
	for _, task := range bundle.Tasks() {
		if task.Name == name {
			return task.Do
		}
	}
	t.Fatalf("canonical runtime has no task %q", name)
	return nil
}

// As the console's door writes it: the next immutable version, then the head moved to it.
func rotateCountPolicy(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, version, required int64) {
	t.Helper()
	now := time.Now().UTC().Add(-100 * time.Millisecond).Truncate(time.Microsecond)
	policyID := provisioning.ConfirmationPolicyID(blockchainID, version)
	if err := db.Omit(clause.Associations).Create(&models.ConfirmationPolicy{
		ID: policyID, BlockchainID: blockchainID, Version: version,
		RequiredConfirmationCount: &required,
		CreatedBy:                 "runtime-test", ChangeReason: "a console count change", ActivatedAt: now, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("write the next confirmation policy: %v", err)
	}
	result := db.Exec(`
		UPDATE confirmation_policy_heads SET policy_id = ?, policy_version = ?
		 WHERE blockchain_id = ?`, policyID, version, blockchainID)
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("move the policy head: %v (%d rows)", result.Error, result.RowsAffected)
	}
}
