package scan

import (
	"context"
	"errors"
	"testing"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"strings"
)

var errInjectedReorgProjection = errors.New("injected reorg projection failure")

type rollbackAcceptanceProjector struct{}

func (rollbackAcceptanceProjector) ReverseReorgTx(
	_ context.Context,
	tx *gorm.DB,
	transactionID uuid.UUID,
	_ time.Time,
) error {
	if err := tx.Exec(
		"INSERT INTO test_reorg_rollback_projections (transaction_id) VALUES (?)",
		transactionID,
	).Error; err != nil {
		return err
	}
	return errInjectedReorgProjection
}

func TestReorgProjectorFailureRollsBackCanonicalRewindAtomically(t *testing.T) {
	fixture := newScannerFixture(t, 8, rollbackAcceptanceProjector{})
	if err := fixture.db.Exec(`
		CREATE TABLE test_reorg_rollback_projections (
			transaction_id UUID PRIMARY KEY
		)
	`).Error; err != nil {
		t.Fatal(err)
	}

	oldHash, txHash := testHash(801), testHash(802)
	fixture.source.setBlock(transferBlock(2, oldHash, testHash(1), txHash))
	fixture.source.setHeads(2, oldHash)
	if _, err := fixture.scanner.RunOnce(t.Context()); err != nil {
		t.Fatalf("ingest canonical transaction: %v", err)
	}

	confirmedAt := time.Now().UTC().Truncate(time.Microsecond)
	result := fixture.db.Model(&models.ChainTransaction{}).
		Where("blockchain_id = ? AND tx_hash = ?", fixture.blockchainID, txHash).
		Updates(map[string]any{
			"state":                      models.ChainTransactionStateConfirmed,
			"current_confirmation_count": 1, "remaining_confirmation_count": 0,
			"progress_percent": 100, "processed_position": 2,
			"confirmed_at": confirmedAt, "scanner_stale": false,
			"confirmation_calculated_at": confirmedAt, "updated_at": confirmedAt,
		})
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("confirm transaction fixture: rows=%d err=%v", result.RowsAffected, result.Error)
	}
	balanceStore := seedProjectionFailureBalance(t, fixture)
	balances, err := balanceStore.GetProjectBalances(t.Context(), fixture.blockchainID)
	if err != nil || len(balances) != 1 || balances[0].Confirmed.String() != "1" ||
		balances[0].Available.String() != "1" || !balances[0].Spendable {
		t.Fatalf("healthy pre-reorg balance = %#v err=%v", balances, err)
	}

	newHash2, hash3 := testHash(803), testHash(804)
	fixture.source.setBlock(emptyBlock(1, testHash(1), testHash(0)))
	fixture.source.setBlock(emptyBlock(2, newHash2, testHash(1)))
	fixture.source.setBlock(emptyBlock(3, hash3, newHash2))
	fixture.source.setHeads(3, hash3)

	_, err = fixture.scanner.RunOnce(t.Context())
	if !errors.Is(err, ErrHalted) {
		t.Fatalf("projector failure = %v", err)
	}

	var transaction models.ChainTransaction
	if err := fixture.db.First(&transaction, "blockchain_id = ? AND tx_hash = ?", fixture.blockchainID, txHash).Error; err != nil {
		t.Fatal(err)
	}
	if transaction.State != models.ChainTransactionStateConfirmed || transaction.InclusionBlockHash == nil ||
		*transaction.InclusionBlockHash != oldHash || transaction.RevertedAt != nil {
		t.Fatalf("failed projection leaked reverted transaction state: %#v", transaction)
	}

	var canonicalBlocks, canonicalEvents, projectionRows int64
	fixture.db.Model(&models.ChainBlock{}).
		Where("blockchain_id = ? AND position = 2 AND block_hash = ? AND status = 'canonical'", fixture.blockchainID, oldHash).
		Count(&canonicalBlocks)
	fixture.db.Model(&models.ChainEvent{}).
		Where("chain_transaction_id = ? AND status = 'canonical'", transaction.ID).
		Count(&canonicalEvents)
	fixture.db.Table("test_reorg_rollback_projections").Count(&projectionRows)
	if canonicalBlocks != 1 || canonicalEvents != 2 || projectionRows != 0 {
		t.Fatalf(
			"rollback blocks/events/projections = %d/%d/%d, want 1/2/0",
			canonicalBlocks, canonicalEvents, projectionRows,
		)
	}

	checkpoint := fixture.checkpoint(t)
	if checkpoint.NextPosition != 3 || checkpoint.LastBlockHash == nil || *checkpoint.LastBlockHash != oldHash ||
		!checkpoint.ScannerStale || checkpoint.HaltedAt == nil || checkpoint.HaltReason == nil ||
		*checkpoint.HaltReason != "reorg_projection_failed" {
		t.Fatalf("failed projection changed canonical checkpoint anchor: %#v", checkpoint)
	}
	balances, err = balanceStore.GetProjectBalances(t.Context(), fixture.blockchainID)
	if err != nil || len(balances) != 1 || balances[0].Confirmed.String() != "1" ||
		balances[0].Available.String() != "0" || balances[0].Spendable {
		t.Fatalf("halted post-rollback balance = %#v err=%v", balances, err)
	}
}

func seedProjectionFailureBalance(t *testing.T, fixture scannerFixture) *repositories.SQLExternalAPIStore {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	verifiedPosition := int64(1)
	assetState := models.ChainAssetState{
		ChainAssetID: fixture.assetID, BlockchainID: fixture.blockchainID,
		State: models.ChainAssetStateActive, DepositEnabled: true,
		WithdrawEnabled: true, SweepEnabled: true, AllowlistRevision: 1,
		VerifiedPosition: &verifiedPosition,
		Verification:     datatypes.JSON([]byte(`{"projection_failure_test":true}`)),
	}
	if err := fixture.db.Omit(clause.Associations).Create(&assetState).Error; err != nil {
		t.Fatalf("seed projection failure asset state: %v", err)
	}
	walletID, metaID := uuid.New(), uuid.New()
	addressType, address := "evm_hex", "0x"+strings.Repeat("7a", 20)
	rows := []any{
		&models.WalletMeta{ID: metaID, MainWallet: "0x" + strings.Repeat("7b", 20), BlockchainID: fixture.blockchainID},
		&models.Wallet{ID: walletID, Address: address, MetaID: metaID, Index: 1, DerivationPath: "m/44'/60'/0'/0/1"},
		&models.DepositWallet{
			ID: walletID, BlockchainID: fixture.blockchainID, WalletID: &walletID,
			ExternalID: "projection-failure-balance", RequestedAddressType: addressType,
			ActualAddressType: &addressType, Address: &address,
			Status: models.DepositWalletStatusActive, HistorySyncStatus: models.DepositHistorySyncStatusPending,
			MaxAttempts: 1, AttemptCount: 1, RequestedBy: "projection-failure-test",
			CompletedAt: &now, CreatedAt: now, UpdatedAt: now,
		},
		&models.DepositWalletRequestedAsset{
			DepositWalletID: walletID, BlockchainID: fixture.blockchainID,
			ChainAssetID: fixture.assetID, AllowlistRevision: 1, CreatedAt: now,
		},
	}
	for _, row := range rows {
		if err := fixture.db.Omit(clause.Associations).Create(row).Error; err != nil {
			t.Fatalf("seed projection failure balance row %T: %v", row, err)
		}
	}
	account := models.ProjectAssetAccount{
		ID: uuid.New(), BlockchainID: fixture.blockchainID,
		ChainAssetID: fixture.assetID, Status: models.ProjectAssetAccountStatusActive,
		Metadata: datatypes.JSON([]byte(`{"projection_failure_test":true}`)),
	}
	if err := fixture.db.Omit(clause.Associations).Create(&account).Error; err != nil {
		t.Fatalf("seed projection failure account: %v", err)
	}
	audit := models.AuditEvent{
		ID: uuid.New(), ActorType: models.AuditActorTypeSystem,
		ActorID: "projection-failure-test", Action: "projection_failure.balance.seed",
		TargetType: "project_asset_account", TargetID: account.ID.String(),
		Metadata: datatypes.JSON([]byte(`{"test":true}`)), OccurredAt: now,
	}
	if err := fixture.db.Omit(clause.Associations).Create(&audit).Error; err != nil {
		t.Fatalf("seed projection failure audit: %v", err)
	}
	amount := testutil.MustParseExactAmount("1")
	posting := models.ProjectAssetPosting{
		ID: uuid.New(), ProjectAssetAccountID: account.ID,
		BlockchainID: fixture.blockchainID, ChainAssetID: fixture.assetID,
		Direction: models.ProjectAssetPostingDirectionCredit, Amount: amount, RawAmount: amount.String(),
		Role:         models.ProjectAssetPostingRoleAdjustment,
		SourceType:   models.ProjectAssetPostingSourceOperatorAdjustment,
		AuditEventID: &audit.ID, CreatedBy: "projection-failure-test", EffectiveAt: now,
	}
	if err := fixture.db.Omit(clause.Associations).Create(&posting).Error; err != nil {
		t.Fatalf("seed projection failure posting: %v", err)
	}
	store, err := repositories.NewSQLExternalAPIStore(
		fixture.db, []uuid.UUID{fixture.blockchainID}, nil, nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	return store
}
