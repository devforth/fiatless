package repositories_test

import (
	"database/sql"
	"strings"
	"testing"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func seedChainEventFoundationParents(t *testing.T, db *gorm.DB) (uuid.UUID, uuid.UUID) {
	t.Helper()

	coinID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Coin{
		ID: coinID, Code: "xrpl-foundation-" + coinID.String(), Name: "XRPL issued asset", Symbol: "USD", IsActive: true,
	}).Error; err != nil {
		t.Fatalf("seed coin: %v", err)
	}
	chainID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Chain{
		ID: chainID, Code: "xrpl-foundation-" + chainID.String(), Name: "XRPL", Symbol: "XRP", IsActive: true,
	}).Error; err != nil {
		t.Fatalf("seed chain: %v", err)
	}
	blockchainID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Blockchain{
		ID: blockchainID, ChainID: chainID, Name: "XRPL Test", Symbol: "XRP", Network: "FOUNDATION_TEST",
	}).Error; err != nil {
		t.Fatalf("seed blockchain: %v", err)
	}
	contract := "USD:rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	tokenID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Token{
		ID: tokenID, CoinID: coinID, ContractAddress: &contract, Name: "Issued USD", Symbol: "USD",
		BlockchainID: blockchainID, Decimals: 0,
	}).Error; err != nil {
		t.Fatalf("seed compatibility token: %v", err)
	}
	return blockchainID, tokenID
}

func seedAllowlistAndXRPLAsset(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) uuid.UUID {
	t.Helper()
	// Migration 92 refuses an issued currency whose issuer this deployment has
	// not approved: holding a company's paper at all is a decision that precedes
	// listing any of its currencies.
	if err := db.Exec(`
		INSERT INTO xrpl_supported_issuers (
			blockchain_id, issuer_address, requires_authorization,
			approved_by, reason, created_at
		) VALUES (?, 'rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh', false,
			'chain-event-foundation-fixture', 'fixture', now())
		ON CONFLICT DO NOTHING
	`, blockchainID).Error; err != nil {
		t.Fatalf("approve the fixture's XRPL issuer: %v", err)
	}
	t.Helper()
	var tokenIdentity struct {
		CoinID uuid.UUID
	}
	if err := db.Table("tokens").
		Select("coin_id").
		Where("blockchain_id = ?", blockchainID).
		Order("created_at, id").
		Limit(1).
		Scan(&tokenIdentity).Error; err != nil {
		t.Fatalf("resolve canonical asset coin: %v", err)
	}
	coinID := tokenIdentity.CoinID
	if coinID == uuid.Nil {
		t.Fatal("resolve canonical asset coin: no compatibility token found")
	}

	manifest := datatypes.JSON([]byte(`[{"asset_key":"xrpl:USD:rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh","standard":"xrpl_issued"}]`))
	if err := db.Omit(clause.Associations).Create(&models.AssetAllowlistRevision{
		BlockchainID: blockchainID,
		Revision:     1,
		Manifest:     manifest,
		AssetCount:   1,
		ContentHash:  "sha256:foundation-revision-1",
		CreatedBy:    "chain-event-foundation-test",
		ActivatedAt:  time.Now().UTC(),
	}).Error; err != nil {
		t.Fatalf("seed allowlist revision: %v", err)
	}

	assetID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.CanonicalAsset{
		ID:                 assetID,
		LegacyTokenID:      nil,
		CoinID:             coinID,
		BlockchainID:       blockchainID,
		AssetKey:           "xrpl:USD:rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		Standard:           models.AssetStandardXRPLIssued,
		AmountModel:        ledger.AmountModelXRPLDecimal,
		Decimals:           nil,
		Identity:           datatypes.JSON([]byte(`{"currency":"USD","issuer":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"}`)),
		RegisteredRevision: 1,
	}).Error; err != nil {
		t.Fatalf("seed chain asset: %v", err)
	}
	return assetID
}

func TestChainEventFoundationExactEffectsAndNextCheckpoint(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID, _ := seedChainEventFoundationParents(t, db)
	assetID := seedAllowlistAndXRPLAsset(t, db, blockchainID)

	hash := "ledger-hash-100"
	blockID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.ChainBlock{
		ID:           blockID,
		BlockchainID: blockchainID,
		Position:     100,
		BlockHash:    &hash,
		Status:       models.ChainBlockStatusCanonical,
		Finality:     models.ChainFinalityFinalized,
		Metadata:     datatypes.JSON([]byte(`{}`)),
	}).Error; err != nil {
		t.Fatalf("create canonical block: %v", err)
	}

	checkpointID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.ChainSyncCheckpoint{
		ID:                checkpointID,
		BlockchainID:      blockchainID,
		Stream:            "live:validated-ledgers",
		NextPosition:      101,
		LastBlockID:       &blockID,
		LastBlockHash:     &hash,
		AllowlistRevision: 1,
	}).Error; err != nil {
		t.Fatalf("create checkpoint: %v", err)
	}

	eventID := uuid.New()
	position := int64(100)
	if err := db.Omit(clause.Associations).Create(&models.ChainEvent{
		ID:                eventID,
		BlockchainID:      blockchainID,
		BlockID:           &blockID,
		BlockPosition:     &position,
		BlockHash:         &hash,
		EventKey:          "xrpl:TXHASH:trustline-deltas",
		TxID:              "TXHASH",
		EventKind:         "validated_transaction",
		Source:            models.ChainEventSourceNode,
		Status:            models.ChainEventStatusCanonical,
		Finality:          models.ChainFinalityFinalized,
		AllowlistRevision: 1,
		Metadata:          datatypes.JSON([]byte(`{}`)),
	}).Error; err != nil {
		t.Fatalf("create event: %v", err)
	}

	want := ledger.MustParseExactAmount("-12345678901234567890.12345678901234567890123456789")
	effectID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.ChainEffect{
		ID:           effectID,
		BlockchainID: blockchainID,
		EventID:      eventID,
		EffectKey:    "trustline-delta:ripple-state-index:tracked-account",
		EffectIndex:  0,
		ChainAssetID: assetID,
		Address:      "rTrackedAccount",
		Amount:       want,
		RawAmount:    "-12345678901234567890.12345678901234567890123456789",
		Kind:         models.ChainEffectKindBalanceDelta,
		Metadata:     datatypes.JSON([]byte(`{"ledger_entry_type":"RippleState"}`)),
	}).Error; err != nil {
		t.Fatalf("create exact effect: %v", err)
	}

	var got models.ChainEffect
	if err := db.First(&got, "id = ?", effectID).Error; err != nil {
		t.Fatalf("reload exact effect: %v", err)
	}
	if got.Amount.Cmp(want) != 0 {
		t.Fatalf("exact amount round trip = %s, want %s", got.Amount.String(), want.String())
	}
	if got.RawAmount != want.String() {
		t.Fatalf("raw amount = %q, want %q", got.RawAmount, want.String())
	}

	// A historical provider replay must converge on the node event's canonical
	// key instead of creating a second source-specific ledger event.
	if err := db.Omit(clause.Associations).Create(&models.ChainEvent{
		ID:                uuid.New(),
		BlockchainID:      blockchainID,
		BlockPosition:     &position,
		BlockHash:         &hash,
		EventKey:          "xrpl:TXHASH:trustline-deltas",
		TxID:              "TXHASH",
		EventKind:         "validated_transaction",
		Source:            models.ChainEventSourceIndexer,
		Status:            models.ChainEventStatusCanonical,
		Finality:          models.ChainFinalityFinalized,
		AllowlistRevision: 1,
		Metadata:          datatypes.JSON([]byte(`{}`)),
	}).Error; err == nil {
		t.Fatal("indexer replay with duplicate canonical event key unexpectedly succeeded")
	}

	if err := db.Omit(clause.Associations).Create(&models.ChainEffect{
		ID:           uuid.New(),
		BlockchainID: blockchainID,
		EventID:      eventID,
		EffectKey:    "trustline-delta:ripple-state-index:tracked-account",
		EffectIndex:  1,
		ChainAssetID: assetID,
		Address:      "rTrackedAccount",
		Amount:       ledger.MustParseExactAmount("1"),
		RawAmount:    "1",
		Kind:         models.ChainEffectKindBalanceDelta,
		Metadata:     datatypes.JSON([]byte(`{}`)),
	}).Error; err == nil {
		t.Fatal("duplicate canonical effect key unexpectedly succeeded")
	}

	var checkpoint models.ChainSyncCheckpoint
	if err := db.First(&checkpoint, "id = ?", checkpointID).Error; err != nil {
		t.Fatalf("reload checkpoint: %v", err)
	}
	if checkpoint.NextPosition != 101 {
		t.Fatalf("next position = %d, want 101", checkpoint.NextPosition)
	}

	var precision, scale sql.NullInt64
	if err := db.Raw(`
		SELECT numeric_precision, numeric_scale
		FROM information_schema.columns
		WHERE table_schema = current_schema()
		  AND table_name = 'chain_effects'
		  AND column_name = 'amount'
	`).Row().Scan(&precision, &scale); err != nil {
		t.Fatalf("inspect amount column: %v", err)
	}
	if precision.Valid || scale.Valid {
		t.Fatalf("chain_effects.amount has typmod precision=%v scale=%v; want unbounded NUMERIC", precision, scale)
	}
}

func TestChainBlocksRetainReorgCandidatesAndOneCanonicalPosition(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID, _ := seedChainEventFoundationParents(t, db)

	orphanHash := "block-200-a"
	canonicalHash := "block-200-b"
	for _, block := range []models.ChainBlock{
		{
			ID: uuid.New(), BlockchainID: blockchainID, Position: 200, BlockHash: &orphanHash,
			Status: models.ChainBlockStatusOrphaned, Finality: models.ChainFinalityConfirmed,
			Metadata: datatypes.JSON([]byte(`{}`)),
		},
		{
			ID: uuid.New(), BlockchainID: blockchainID, Position: 200, BlockHash: &canonicalHash,
			Status: models.ChainBlockStatusCanonical, Finality: models.ChainFinalityConfirmed,
			Metadata: datatypes.JSON([]byte(`{}`)),
		},
	} {
		block := block
		if err := db.Omit(clause.Associations).Create(&block).Error; err != nil {
			t.Fatalf("create reorg block %s: %v", *block.BlockHash, err)
		}
	}

	competingHash := "block-200-c"
	err := db.Omit(clause.Associations).Create(&models.ChainBlock{
		ID: uuid.New(), BlockchainID: blockchainID, Position: 200, BlockHash: &competingHash,
		Status: models.ChainBlockStatusCanonical, Finality: models.ChainFinalityConfirmed,
		Metadata: datatypes.JSON([]byte(`{}`)),
	}).Error
	if err == nil {
		t.Fatal("second canonical block at one position unexpectedly succeeded")
	}

	if err := db.Omit(clause.Associations).Create(&models.ChainBlock{
		ID: uuid.New(), BlockchainID: blockchainID, Position: 201,
		Status: models.ChainBlockStatusSkipped, Finality: models.ChainFinalityFinalized,
		Metadata: datatypes.JSON([]byte(`{"reason":"slot skipped"}`)),
	}).Error; err != nil {
		t.Fatalf("create skipped slot: %v", err)
	}

	var count int64
	if err := db.Model(&models.ChainBlock{}).Where("blockchain_id = ? AND position = ?", blockchainID, 200).Count(&count).Error; err != nil {
		t.Fatalf("count reorg candidates: %v", err)
	}
	if count != 2 {
		t.Fatalf("reorg candidate count = %d, want 2", count)
	}
}

func TestAssetAllowlistRevisionCannotBeMutated(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID, _ := seedChainEventFoundationParents(t, db)

	revision := &models.AssetAllowlistRevision{
		BlockchainID: blockchainID,
		Revision:     1,
		Manifest:     datatypes.JSON([]byte(`[]`)),
		AssetCount:   0,
		ContentHash:  "sha256:immutable-foundation",
		CreatedBy:    "chain-event-foundation-test",
		ActivatedAt:  time.Now().UTC(),
	}
	if err := db.Omit(clause.Associations).Create(revision).Error; err != nil {
		t.Fatalf("create immutable revision: %v", err)
	}

	err := db.Model(&models.AssetAllowlistRevision{}).
		Where("blockchain_id = ? AND revision = ?", blockchainID, 1).
		Update("content_hash", "sha256:changed").Error
	if err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("revision update error = %v, want immutable trigger error", err)
	}

	err = db.Where("blockchain_id = ? AND revision = ?", blockchainID, 1).
		Delete(&models.AssetAllowlistRevision{}).Error
	if err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("revision delete error = %v, want immutable trigger error", err)
	}
}

func TestChainAndAssetCodecIdentityCannotBeMutated(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID, _ := seedChainEventFoundationParents(t, db)
	assetID := seedAllowlistAndXRPLAsset(t, db, blockchainID)

	var identity struct {
		ChainID uuid.UUID
	}
	if err := db.Table("blockchains").Select("chain_id").Where("id = ?", blockchainID).Scan(&identity).Error; err != nil {
		t.Fatalf("resolve chain id: %v", err)
	}
	chainID := identity.ChainID
	assertImmutable := func(name string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "immutable") {
			t.Fatalf("%s error = %v, want immutable trigger error", name, err)
		}
	}

	assertImmutable("chain code", db.Model(&models.Chain{}).Where("id = ?", chainID).
		Update("code", "changed-code").Error)
	assertImmutable("blockchain network", db.Model(&models.Blockchain{}).Where("id = ?", blockchainID).
		Update("network", "CHANGED_NETWORK").Error)
	assertImmutable("asset standard", db.Model(&models.ChainAsset{}).Where("id = ?", assetID).
		Update("standard", models.AssetStandardNative).Error)
	assertImmutable("asset delete", db.Where("id = ?", assetID).Delete(&models.ChainAsset{}).Error)

	// Display and lifecycle metadata remain mutable; identity immutability must
	// not freeze normal operator-facing labels.
	if err := db.Model(&models.Blockchain{}).Where("id = ?", blockchainID).
		Update("name", "XRPL renamed display").Error; err != nil {
		t.Fatalf("update mutable display name: %v", err)
	}
}

func TestChainEventFoundationMigrationRoundTripAndLegacyBootstrap(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	testutil.ApplyDownMigrationsFrom(t, db, 3)

	for _, relation := range []string{
		"asset_allowlist_revisions",
		"chain_assets",
		"chain_blocks",
		"chain_sync_checkpoints",
		"chain_events",
		"chain_effects",
		"uq_tokens_id_blockchain",
	} {
		var exists bool
		if err := db.Raw("SELECT to_regclass(?) IS NOT NULL", "public."+relation).Scan(&exists).Error; err != nil {
			t.Fatalf("inspect relation %s: %v", relation, err)
		}
		if exists {
			t.Fatalf("relation %s still exists after down migration", relation)
		}
	}

	var legacyTokensExist bool
	if err := db.Raw("SELECT to_regclass('public.tokens') IS NOT NULL").Scan(&legacyTokensExist).Error; err != nil {
		t.Fatalf("inspect legacy tokens table: %v", err)
	}
	if !legacyTokensExist {
		t.Fatal("down migration removed the legacy tokens table")
	}

	blockchainID, tokenID := seedChainEventFoundationParents(t, db)
	contract := "0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48"
	if err := db.Model(&models.Token{}).Where("id = ?", tokenID).Updates(map[string]any{
		"type":             models.TokenTypeERC20,
		"contract_address": contract,
		"decimals":         6,
	}).Error; err != nil {
		t.Fatalf("prepare legacy ERC-20 token: %v", err)
	}

	testutil.ApplyUpMigrationsFrom(t, db, 3)

	var asset models.ChainAsset
	if err := db.First(&asset, "id = ?", tokenID).Error; err != nil {
		t.Fatalf("load bootstrapped chain asset: %v", err)
	}
	if asset.LegacyTokenID == nil || *asset.LegacyTokenID != tokenID {
		t.Fatalf("legacy token link = %v, want %s", asset.LegacyTokenID, tokenID)
	}
	if asset.BlockchainID != blockchainID {
		t.Fatalf("asset blockchain = %s, want %s", asset.BlockchainID, blockchainID)
	}
	if asset.Standard != models.AssetStandardEVMERC20 {
		t.Fatalf("asset standard = %q, want %q", asset.Standard, models.AssetStandardEVMERC20)
	}
	if asset.AssetKey != "evm:erc20:"+strings.ToLower(contract) {
		t.Fatalf("canonical asset key = %q", asset.AssetKey)
	}
	if asset.Decimals == nil || *asset.Decimals != 6 {
		t.Fatalf("asset decimals = %v, want 6", asset.Decimals)
	}

	var checkpoints int64
	if err := db.Model(&models.ChainSyncCheckpoint{}).Count(&checkpoints).Error; err != nil {
		t.Fatalf("count checkpoints after legacy bootstrap: %v", err)
	}
	if checkpoints != 0 {
		t.Fatalf("migration cut over %d legacy checkpoints; want none", checkpoints)
	}
}
