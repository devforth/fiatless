package repositories_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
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

func seedConfirmationBlockchain(t *testing.T, db *gorm.DB, prefix, network string) uuid.UUID {
	t.Helper()

	coinID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Coin{
		ID:       coinID,
		Code:     prefix + "-coin-" + coinID.String(),
		Name:     prefix + " native",
		Symbol:   strings.ToUpper(prefix),
		IsActive: true,
	}).Error; err != nil {
		t.Fatalf("seed %s coin: %v", prefix, err)
	}

	chainID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Chain{
		ID:       chainID,
		Code:     prefix + "-chain-" + chainID.String(),
		Name:     prefix,
		Symbol:   strings.ToUpper(prefix),
		IsActive: true,
	}).Error; err != nil {
		t.Fatalf("seed %s chain: %v", prefix, err)
	}

	blockchainID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Blockchain{
		ID:      blockchainID,
		ChainID: chainID,
		Name:    prefix + " " + network,
		Symbol:  strings.ToUpper(prefix),
		Network: models.BlockchainNetwork(network),
	}).Error; err != nil {
		t.Fatalf("seed %s blockchain: %v", prefix, err)
	}
	return blockchainID
}

func seedConfirmationAllowlist(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) {
	t.Helper()

	if err := db.Omit(clause.Associations).Create(&models.AssetAllowlistRevision{
		BlockchainID: blockchainID,
		Revision:     1,
		Manifest:     datatypes.JSON([]byte(`[]`)),
		AssetCount:   0,
		ContentHash:  "sha256:confirmation-" + blockchainID.String(),
		CreatedBy:    "confirmation-persistence-test",
		ActivatedAt:  time.Now().UTC(),
	}).Error; err != nil {
		t.Fatalf("seed confirmation allowlist: %v", err)
	}
}

func createConfirmationPolicy(
	t *testing.T,
	db *gorm.DB,
	policyID, blockchainID uuid.UUID,
	version int64,
	mode models.ConfirmationPolicyMode,
	required *int64,
	target *models.ConfirmationPhase,
) models.ConfirmationPolicy {
	t.Helper()

	createdAt := time.Now().UTC()
	policy := models.ConfirmationPolicy{
		ID:                        policyID,
		BlockchainID:              blockchainID,
		Version:                   version,
		Mode:                      mode,
		RequiredConfirmationCount: required,
		TargetPhase:               target,
		CreatedBy:                 "confirmation-persistence-test",
		ChangeReason:              "versioned test policy",
		ActivatedAt:               createdAt,
		CreatedAt:                 createdAt,
	}
	if err := db.Omit(clause.Associations).Create(&policy).Error; err != nil {
		t.Fatalf("create confirmation policy %s/%d: %v", policyID, version, err)
	}
	return policy
}

func newDetectedCountTransaction(
	blockchainID, policyID uuid.UUID,
	version, required int64,
	txHash string,
) models.ChainTransaction {
	calculatedAt := time.Now().UTC()
	return models.ChainTransaction{
		ID:                         uuid.New(),
		BlockchainID:               blockchainID,
		TxHash:                     txHash,
		State:                      models.ChainTransactionStateDetected,
		EffectivePolicyID:          policyID,
		EffectivePolicyVersion:     version,
		ConfirmationMode:           models.ConfirmationPolicyModeCount,
		RequiredConfirmationCount:  confirmationPersistencePtr(required),
		CurrentConfirmationCount:   confirmationPersistencePtr(int64(0)),
		RemainingConfirmationCount: confirmationPersistencePtr(required),
		ProgressPercent:            confirmationPersistencePtr(int16(0)),
		ConfirmationCalculatedAt:   calculatedAt,
		ScannerStale:               true,
		Metadata:                   datatypes.JSON([]byte(`{}`)),
		CreatedAt:                  calculatedAt,
		UpdatedAt:                  calculatedAt,
	}
}

func TestConfirmationPersistenceTronFiveOfNineteen(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedConfirmationBlockchain(t, db, "tron-confirmation", "MAINNET")
	policyID := uuid.New()
	required := int64(19)
	createConfirmationPolicy(
		t, db, policyID, blockchainID, 3,
		models.ConfirmationPolicyModeCount,
		&required,
		nil,
	)

	headActivatedAt := time.Now().UTC()
	head := models.ConfirmationPolicyHead{
		BlockchainID:     blockchainID,
		PolicyID:         policyID,
		PolicyVersion:    3,
		ActivatedBy:      "ops@example.test",
		ActivationReason: "Tron mainnet confirmation default",
		ActivatedAt:      headActivatedAt,
		CreatedAt:        headActivatedAt,
		UpdatedAt:        headActivatedAt,
	}
	if err := db.Omit(clause.Associations).Create(&head).Error; err != nil {
		t.Fatalf("create confirmation policy head: %v", err)
	}

	inclusion := int64(67_123_450)
	processed := inclusion + 4
	requiredPosition := inclusion + 18
	current := int64(5)
	remaining := int64(14)
	progress := int16(26)
	scannerLag := int64(2)
	blockHash := "tron-block-67123450"
	blockID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.ChainBlock{
		ID:           blockID,
		BlockchainID: blockchainID,
		Position:     inclusion,
		BlockHash:    &blockHash,
		Status:       models.ChainBlockStatusCanonical,
		Finality:     models.ChainFinalityConfirmed,
		Metadata:     datatypes.JSON([]byte(`{}`)),
	}).Error; err != nil {
		t.Fatalf("create Tron inclusion block: %v", err)
	}

	fee := ledger.MustParseExactAmount("12345678901234567890.12345678901234567890123456789")
	rawFee := fee.String()
	sender := "TConfirmationSender"
	recipient := "TConfirmationRecipient"
	calculatedAt := time.Now().UTC()
	transaction := models.ChainTransaction{
		ID:                         uuid.New(),
		BlockchainID:               blockchainID,
		TxHash:                     "tron-confirmation-transaction",
		InclusionBlockID:           &blockID,
		InclusionPosition:          &inclusion,
		InclusionBlockHash:         &blockHash,
		State:                      models.ChainTransactionStateConfirming,
		EffectivePolicyID:          policyID,
		EffectivePolicyVersion:     3,
		ConfirmationMode:           models.ConfirmationPolicyModeCount,
		RequiredConfirmationCount:  &required,
		CurrentConfirmationCount:   &current,
		RemainingConfirmationCount: &remaining,
		ProgressPercent:            &progress,
		RequiredPosition:           &requiredPosition,
		ProcessedPosition:          &processed,
		ConfirmationCalculatedAt:   calculatedAt,
		ScannerStale:               false,
		ScannerLag:                 &scannerLag,
		Fee:                        &fee,
		RawFee:                     &rawFee,
		SenderAddress:              &sender,
		RecipientAddress:           &recipient,
		Metadata:                   datatypes.JSON([]byte(`{"source":"node"}`)),
		CreatedAt:                  calculatedAt,
		UpdatedAt:                  calculatedAt,
	}
	if err := db.Omit(clause.Associations).Create(&transaction).Error; err != nil {
		t.Fatalf("create Tron 5/19 confirmation snapshot: %v", err)
	}

	var got models.ChainTransaction
	if err := db.First(&got, "id = ?", transaction.ID).Error; err != nil {
		t.Fatalf("reload Tron confirmation snapshot: %v", err)
	}
	if got.CurrentConfirmationCount == nil || *got.CurrentConfirmationCount != 5 ||
		got.RequiredConfirmationCount == nil || *got.RequiredConfirmationCount != 19 ||
		got.RemainingConfirmationCount == nil || *got.RemainingConfirmationCount != 14 {
		t.Fatalf(
			"confirmation progress = %v/%v remaining %v, want 5/19 remaining 14",
			got.CurrentConfirmationCount,
			got.RequiredConfirmationCount,
			got.RemainingConfirmationCount,
		)
	}
	if got.ProgressPercent == nil || *got.ProgressPercent != 26 {
		t.Fatalf("progress percent = %v, want 26", got.ProgressPercent)
	}
	if got.Fee == nil || got.Fee.Cmp(fee) != 0 || got.RawFee == nil || *got.RawFee != fee.String() {
		t.Fatalf("exact fee round trip = %v raw %v, want %s", got.Fee, got.RawFee, fee.String())
	}
	if got.EffectivePolicyID != policyID || got.EffectivePolicyVersion != 3 {
		t.Fatalf("effective policy = %s/%d, want %s/3", got.EffectivePolicyID, got.EffectivePolicyVersion, policyID)
	}
	if got.ScannerStale || got.ScannerLag == nil || *got.ScannerLag != 2 {
		t.Fatalf("scanner freshness = stale:%v lag:%v, want false/2", got.ScannerStale, got.ScannerLag)
	}

	var precision, scale sql.NullInt64
	if err := db.Raw(`
		SELECT numeric_precision, numeric_scale
		FROM information_schema.columns
		WHERE table_schema = current_schema()
		  AND table_name = 'chain_transactions'
		  AND column_name = 'fee'
	`).Row().Scan(&precision, &scale); err != nil {
		t.Fatalf("inspect chain transaction fee column: %v", err)
	}
	if precision.Valid || scale.Valid {
		t.Fatalf("chain_transactions.fee has typmod precision=%v scale=%v; want unbounded NUMERIC", precision, scale)
	}
}

func TestConfirmationPoliciesAreImmutableAndHeadIsSingleMutableSelector(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedConfirmationBlockchain(t, db, "policy-head", "MAINNET")
	policyID := uuid.New()
	required19 := int64(19)
	createConfirmationPolicy(
		t, db, policyID, blockchainID, 1,
		models.ConfirmationPolicyModeCount,
		&required19,
		nil,
	)

	headActivatedAt := time.Now().UTC()
	head := models.ConfirmationPolicyHead{
		BlockchainID:     blockchainID,
		PolicyID:         policyID,
		PolicyVersion:    1,
		ActivatedBy:      "first-actor",
		ActivationReason: "initial confirmation policy",
		ActivatedAt:      headActivatedAt,
		CreatedAt:        headActivatedAt,
		UpdatedAt:        headActivatedAt,
	}
	if err := db.Omit(clause.Associations).Create(&head).Error; err != nil {
		t.Fatalf("create initial policy head: %v", err)
	}

	err := db.Model(&models.ConfirmationPolicy{}).
		Where("id = ? AND version = ?", policyID, 1).
		Update("required_confirmation_count", 20).Error
	if err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("policy update error = %v, want immutable trigger error", err)
	}
	err = db.Where("id = ? AND version = ?", policyID, 1).
		Delete(&models.ConfirmationPolicy{}).Error
	if err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("policy delete error = %v, want immutable trigger error", err)
	}

	required20 := int64(20)
	createConfirmationPolicy(
		t, db, policyID, blockchainID, 2,
		models.ConfirmationPolicyModeCount,
		&required20,
		nil,
	)

	duplicateHead := head
	duplicateHead.PolicyVersion = 2
	duplicateHead.ActivatedBy = "duplicate-actor"
	if err := db.Omit(clause.Associations).Create(&duplicateHead).Error; err == nil {
		t.Fatal("second active policy head for one blockchain unexpectedly succeeded")
	}

	now := time.Now().UTC()
	if err := db.Model(&models.ConfirmationPolicyHead{}).
		Where("blockchain_id = ?", blockchainID).
		Updates(map[string]any{
			"policy_version":    2,
			"activated_by":      "rotation-actor",
			"activation_reason": "increase required confirmations",
			"activated_at":      now,
			"updated_at":        now,
		}).Error; err != nil {
		t.Fatalf("move mutable policy head to version 2: %v", err)
	}

	var gotHead models.ConfirmationPolicyHead
	if err := db.First(&gotHead, "blockchain_id = ?", blockchainID).Error; err != nil {
		t.Fatalf("reload policy head: %v", err)
	}
	if gotHead.PolicyID != policyID || gotHead.PolicyVersion != 2 || gotHead.ActivatedBy != "rotation-actor" {
		t.Fatalf("updated policy head = %+v, want policy %s/2 by rotation-actor", gotHead, policyID)
	}

	tx := newDetectedCountTransaction(blockchainID, policyID, 1, 19, "immutable-policy-snapshot")
	if err := db.Omit(clause.Associations).Create(&tx).Error; err != nil {
		t.Fatalf("create transaction on prior policy version: %v", err)
	}
	err = db.Model(&models.ChainTransaction{}).
		Where("id = ?", tx.ID).
		Update("effective_policy_version", 2).Error
	if err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("transaction policy rewrite error = %v, want immutable snapshot error", err)
	}
}

func TestConfirmationPersistencePhaseSnapshotsUseNullCounts(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	solanaID := seedConfirmationBlockchain(t, db, "solana-confirmation", "MAINNET")
	xrplID := seedConfirmationBlockchain(t, db, "xrpl-confirmation", "MAINNET")

	solanaPolicyID := uuid.New()
	solanaTarget := models.ConfirmationPhaseFinalized
	createConfirmationPolicy(
		t, db, solanaPolicyID, solanaID, 1,
		models.ConfirmationPolicyModeCommitment,
		nil,
		&solanaTarget,
	)
	xrplPolicyID := uuid.New()
	xrplTarget := models.ConfirmationPhaseValidated
	createConfirmationPolicy(
		t, db, xrplPolicyID, xrplID, 1,
		models.ConfirmationPolicyModeValidated,
		nil,
		&xrplTarget,
	)

	solanaPosition := int64(301_000_000)
	solanaProcessed := solanaPosition + 8
	solanaCurrent := models.ConfirmationPhaseConfirmed
	solanaCalculatedAt := time.Now().UTC()
	solana := models.ChainTransaction{
		ID:                       uuid.New(),
		BlockchainID:             solanaID,
		TxHash:                   "solana-phase-transaction",
		InclusionPosition:        &solanaPosition,
		State:                    models.ChainTransactionStateConfirming,
		EffectivePolicyID:        solanaPolicyID,
		EffectivePolicyVersion:   1,
		ConfirmationMode:         models.ConfirmationPolicyModeCommitment,
		TargetPhase:              &solanaTarget,
		ProcessedPosition:        &solanaProcessed,
		CurrentPhase:             &solanaCurrent,
		ConfirmationCalculatedAt: solanaCalculatedAt,
		ScannerStale:             false,
		Metadata:                 datatypes.JSON([]byte(`{}`)),
		CreatedAt:                solanaCalculatedAt,
		UpdatedAt:                solanaCalculatedAt,
	}
	if err := db.Omit(clause.Associations).Create(&solana).Error; err != nil {
		t.Fatalf("create Solana phase snapshot: %v", err)
	}

	xrplPosition := int64(99_000_000)
	xrplCurrent := models.ConfirmationPhaseValidated
	confirmedAt := time.Now().UTC()
	xrpl := models.ChainTransaction{
		ID:                       uuid.New(),
		BlockchainID:             xrplID,
		TxHash:                   "xrpl-validated-transaction",
		InclusionPosition:        &xrplPosition,
		State:                    models.ChainTransactionStateConfirmed,
		EffectivePolicyID:        xrplPolicyID,
		EffectivePolicyVersion:   1,
		ConfirmationMode:         models.ConfirmationPolicyModeValidated,
		TargetPhase:              &xrplTarget,
		ProcessedPosition:        &xrplPosition,
		CurrentPhase:             &xrplCurrent,
		ConfirmationCalculatedAt: confirmedAt,
		ScannerStale:             false,
		ConfirmedAt:              &confirmedAt,
		Metadata:                 datatypes.JSON([]byte(`{}`)),
		CreatedAt:                confirmedAt,
		UpdatedAt:                confirmedAt,
	}
	if err := db.Omit(clause.Associations).Create(&xrpl).Error; err != nil {
		t.Fatalf("create XRPL validated snapshot: %v", err)
	}

	for _, txID := range []uuid.UUID{solana.ID, xrpl.ID} {
		var got models.ChainTransaction
		if err := db.First(&got, "id = ?", txID).Error; err != nil {
			t.Fatalf("reload phase snapshot %s: %v", txID, err)
		}
		if got.RequiredConfirmationCount != nil ||
			got.CurrentConfirmationCount != nil ||
			got.RemainingConfirmationCount != nil ||
			got.ProgressPercent != nil ||
			got.RequiredPosition != nil {
			t.Fatalf("phase transaction %s persisted numeric confirmation fields", txID)
		}
		if got.CurrentPhase == nil || got.TargetPhase == nil {
			t.Fatalf("phase transaction %s has nil current/target phase", txID)
		}
	}
}

func TestConfirmationPersistenceRejectsDedupCrossChainAndContradictions(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	chainA := seedConfirmationBlockchain(t, db, "confirmation-a", "MAINNET")
	chainB := seedConfirmationBlockchain(t, db, "confirmation-b", "MAINNET")
	policyA := uuid.New()
	policyB := uuid.New()
	required := int64(19)
	createConfirmationPolicy(t, db, policyA, chainA, 1, models.ConfirmationPolicyModeCount, &required, nil)
	createConfirmationPolicy(t, db, policyB, chainB, 1, models.ConfirmationPolicyModeCount, &required, nil)

	original := newDetectedCountTransaction(chainA, policyA, 1, 19, "same-hash")
	if err := db.Omit(clause.Associations).Create(&original).Error; err != nil {
		t.Fatalf("create original dedup transaction: %v", err)
	}
	duplicate := newDetectedCountTransaction(chainA, policyA, 1, 19, "same-hash")
	if err := db.Omit(clause.Associations).Create(&duplicate).Error; err == nil {
		t.Fatal("duplicate blockchain/transaction hash unexpectedly succeeded")
	}

	crossPolicy := newDetectedCountTransaction(chainA, policyB, 1, 19, "cross-policy")
	if err := db.Omit(clause.Associations).Create(&crossPolicy).Error; err == nil ||
		!strings.Contains(err.Error(), "does not belong") {
		t.Fatalf("cross-chain policy error = %v, want same-chain rejection", err)
	}

	chainBBlockHash := "chain-b-block"
	chainBBlockID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.ChainBlock{
		ID:           chainBBlockID,
		BlockchainID: chainB,
		Position:     10,
		BlockHash:    &chainBBlockHash,
		Status:       models.ChainBlockStatusCanonical,
		Finality:     models.ChainFinalityConfirmed,
		Metadata:     datatypes.JSON([]byte(`{}`)),
	}).Error; err != nil {
		t.Fatalf("create cross-chain block fixture: %v", err)
	}
	crossBlock := newDetectedCountTransaction(chainA, policyA, 1, 19, "cross-block")
	crossBlock.InclusionBlockID = &chainBBlockID
	crossBlock.InclusionPosition = confirmationPersistencePtr(int64(10))
	crossBlock.RequiredPosition = confirmationPersistencePtr(int64(28))
	if err := db.Omit(clause.Associations).Create(&crossBlock).Error; err == nil ||
		!strings.Contains(err.Error(), "does not belong") {
		t.Fatalf("cross-chain inclusion block error = %v, want same-chain rejection", err)
	}

	chainABlockHash := "chain-a-canonical-block"
	chainABlockID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.ChainBlock{
		ID:           chainABlockID,
		BlockchainID: chainA,
		Position:     11,
		BlockHash:    &chainABlockHash,
		Status:       models.ChainBlockStatusCanonical,
		Finality:     models.ChainFinalityConfirmed,
		Metadata:     datatypes.JSON([]byte(`{}`)),
	}).Error; err != nil {
		t.Fatalf("create canonical hash fixture: %v", err)
	}
	wrongHash := "not-the-canonical-hash"
	hashMismatch := newDetectedCountTransaction(chainA, policyA, 1, 19, "hash-mismatch")
	hashMismatch.State = models.ChainTransactionStateConfirming
	hashMismatch.InclusionBlockID = &chainABlockID
	hashMismatch.InclusionPosition = confirmationPersistencePtr(int64(11))
	hashMismatch.InclusionBlockHash = &wrongHash
	hashMismatch.RequiredPosition = confirmationPersistencePtr(int64(29))
	hashMismatch.CurrentConfirmationCount = confirmationPersistencePtr(int64(1))
	hashMismatch.RemainingConfirmationCount = confirmationPersistencePtr(int64(18))
	hashMismatch.ProgressPercent = confirmationPersistencePtr(int16(5))
	if err := db.Omit(clause.Associations).Create(&hashMismatch).Error; err == nil ||
		!strings.Contains(err.Error(), "position/hash differs") {
		t.Fatalf("inclusion hash mismatch error = %v, want canonical hash rejection", err)
	}

	observedHash := "chain-a-observed-block"
	observedBlockID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.ChainBlock{
		ID:           observedBlockID,
		BlockchainID: chainA,
		Position:     12,
		BlockHash:    &observedHash,
		Status:       models.ChainBlockStatusObserved,
		Finality:     models.ChainFinalityProvisional,
		Metadata:     datatypes.JSON([]byte(`{}`)),
	}).Error; err != nil {
		t.Fatalf("create observed block fixture: %v", err)
	}
	nonCanonical := newDetectedCountTransaction(chainA, policyA, 1, 19, "non-canonical-inclusion")
	nonCanonical.State = models.ChainTransactionStateConfirming
	nonCanonical.InclusionBlockID = &observedBlockID
	nonCanonical.InclusionPosition = confirmationPersistencePtr(int64(12))
	nonCanonical.InclusionBlockHash = &observedHash
	nonCanonical.RequiredPosition = confirmationPersistencePtr(int64(30))
	nonCanonical.CurrentConfirmationCount = confirmationPersistencePtr(int64(1))
	nonCanonical.RemainingConfirmationCount = confirmationPersistencePtr(int64(18))
	nonCanonical.ProgressPercent = confirmationPersistencePtr(int16(5))
	if err := db.Omit(clause.Associations).Create(&nonCanonical).Error; err == nil ||
		!strings.Contains(err.Error(), "canonical inclusion block") {
		t.Fatalf("non-canonical inclusion error = %v, want canonical block rejection", err)
	}

	linked := newDetectedCountTransaction(chainA, policyA, 1, 19, "canonical-link-before-reorg")
	linked.State = models.ChainTransactionStateConfirming
	linked.InclusionBlockID = &chainABlockID
	linked.InclusionPosition = confirmationPersistencePtr(int64(11))
	linked.InclusionBlockHash = &chainABlockHash
	linked.RequiredPosition = confirmationPersistencePtr(int64(29))
	linked.CurrentConfirmationCount = confirmationPersistencePtr(int64(1))
	linked.RemainingConfirmationCount = confirmationPersistencePtr(int64(18))
	linked.ProgressPercent = confirmationPersistencePtr(int16(5))
	if err := db.Omit(clause.Associations).Create(&linked).Error; err != nil {
		t.Fatalf("create canonical linked confirmation: %v", err)
	}
	if err := db.Model(&models.ChainBlock{}).
		Where("id = ?", chainABlockID).
		Update("status", models.ChainBlockStatusOrphaned).Error; err == nil ||
		!strings.Contains(err.Error(), "still has confirming or confirmed") {
		t.Fatalf("orphan block with live confirmation error = %v, want deferred link rejection", err)
	}

	revertedAt := time.Now().UTC()
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&models.ChainTransaction{}).
			Where("id = ?", linked.ID).
			Updates(map[string]any{
				"state":                        models.ChainTransactionStateReverted,
				"inclusion_block_id":           nil,
				"inclusion_position":           nil,
				"inclusion_block_hash":         nil,
				"current_confirmation_count":   int64(0),
				"remaining_confirmation_count": int64(19),
				"progress_percent":             int16(0),
				"required_position":            nil,
				"reverted_at":                  revertedAt,
				"updated_at":                   revertedAt,
			}).Error; err != nil {
			return err
		}
		return tx.Model(&models.ChainBlock{}).
			Where("id = ?", chainABlockID).
			Update("status", models.ChainBlockStatusOrphaned).Error
	}); err != nil {
		t.Fatalf("perform child-first atomic reorg: %v", err)
	}

	seedConfirmationAllowlist(t, db, chainA)
	seedConfirmationAllowlist(t, db, chainB)
	validEventID := uuid.New()
	if err := db.Exec(`
		INSERT INTO chain_events (
			id, blockchain_id, event_key, tx_id, event_kind, source, status,
			finality, allowlist_revision, metadata, chain_transaction_id
		) VALUES (?, ?, ?, ?, 'transfer', 'indexer', 'observed', 'provisional', 1, '{}'::jsonb, ?)
	`, validEventID, chainA, "same-chain-event", original.TxHash, original.ID).Error; err != nil {
		t.Fatalf("link same-chain event to transaction: %v", err)
	}
	if err := db.Exec(`
		INSERT INTO chain_events (
			id, blockchain_id, event_key, tx_id, event_kind, source, status,
			finality, allowlist_revision, metadata, chain_transaction_id
		) VALUES (?, ?, ?, ?, 'transfer', 'indexer', 'observed', 'provisional', 1, '{}'::jsonb, ?)
	`, uuid.New(), chainB, "cross-chain-event", original.TxHash, original.ID).Error; err == nil {
		t.Fatal("cross-chain event-to-transaction link unexpectedly succeeded")
	}

	invalidConfirmed := newDetectedCountTransaction(chainA, policyA, 1, 19, "confirmed-without-timestamp")
	invalidConfirmed.State = models.ChainTransactionStateConfirmed
	invalidConfirmed.CurrentConfirmationCount = confirmationPersistencePtr(int64(19))
	invalidConfirmed.RemainingConfirmationCount = confirmationPersistencePtr(int64(0))
	invalidConfirmed.ProgressPercent = confirmationPersistencePtr(int16(100))
	invalidConfirmed.InclusionPosition = confirmationPersistencePtr(int64(100))
	invalidConfirmed.RequiredPosition = confirmationPersistencePtr(int64(118))
	if err := db.Omit(clause.Associations).Create(&invalidConfirmed).Error; err == nil {
		t.Fatal("confirmed state without confirmed_at unexpectedly succeeded")
	}

	invalidProgress := newDetectedCountTransaction(chainA, policyA, 1, 19, "invalid-progress")
	invalidProgress.RemainingConfirmationCount = confirmationPersistencePtr(int64(18))
	if err := db.Omit(clause.Associations).Create(&invalidProgress).Error; err == nil {
		t.Fatal("contradictory count progress unexpectedly succeeded")
	}

	invalidReverted := newDetectedCountTransaction(chainA, policyA, 1, 19, "reverted-with-inclusion")
	invalidReverted.State = models.ChainTransactionStateReverted
	invalidReverted.InclusionPosition = confirmationPersistencePtr(int64(11))
	invalidReverted.InclusionBlockHash = &chainABlockHash
	invalidReverted.RevertedAt = &invalidReverted.CreatedAt
	invalidReverted.Metadata = datatypes.JSON([]byte(`{"former_inclusion":{"position":11,"hash":"chain-a-canonical-block"}}`))
	if err := db.Omit(clause.Associations).Create(&invalidReverted).Error; err == nil {
		t.Fatal("reverted transaction retaining canonical inclusion fields unexpectedly succeeded")
	}
	validReverted := newDetectedCountTransaction(chainA, policyA, 1, 19, "reverted-with-audit-metadata")
	validReverted.State = models.ChainTransactionStateReverted
	validReverted.RevertedAt = &validReverted.CreatedAt
	validReverted.Metadata = datatypes.JSON([]byte(`{"former_inclusion":{"position":11,"hash":"chain-a-canonical-block"}}`))
	if err := db.Omit(clause.Associations).Create(&validReverted).Error; err != nil {
		t.Fatalf("create reverted transaction with canonical fields cleared: %v", err)
	}

	invalidCalculationTime := newDetectedCountTransaction(chainA, policyA, 1, 19, "calculated-before-created")
	invalidCalculationTime.ConfirmationCalculatedAt = invalidCalculationTime.CreatedAt.Add(-time.Second)
	if err := db.Omit(clause.Associations).Create(&invalidCalculationTime).Error; err == nil {
		t.Fatal("confirmation calculation timestamp before transaction creation unexpectedly succeeded")
	}

	invalidTarget := models.ConfirmationPhaseFinalized
	invalidPolicy := models.ConfirmationPolicy{
		ID:                        uuid.New(),
		BlockchainID:              chainA,
		Version:                   1,
		Mode:                      models.ConfirmationPolicyModeCount,
		RequiredConfirmationCount: &required,
		TargetPhase:               &invalidTarget,
		CreatedBy:                 "invalid-policy-test",
		ChangeReason:              "count must not carry a phase target",
		ActivatedAt:               time.Now().UTC(),
	}
	invalidPolicy.CreatedAt = invalidPolicy.ActivatedAt
	if err := db.Omit(clause.Associations).Create(&invalidPolicy).Error; err == nil {
		t.Fatal("count policy with a phase target unexpectedly succeeded")
	}

	pastActivationPolicy := models.ConfirmationPolicy{
		ID:                        uuid.New(),
		BlockchainID:              chainA,
		Version:                   1,
		Mode:                      models.ConfirmationPolicyModeCount,
		RequiredConfirmationCount: &required,
		CreatedBy:                 "invalid-activation-test",
		ChangeReason:              "activation cannot predate the version",
		CreatedAt:                 time.Now().UTC(),
	}
	pastActivationPolicy.ActivatedAt = pastActivationPolicy.CreatedAt.Add(-time.Second)
	if err := db.Omit(clause.Associations).Create(&pastActivationPolicy).Error; err == nil {
		t.Fatal("policy activation before policy creation unexpectedly succeeded")
	}
}

func TestConfirmationPersistenceMigrationRoundTrip(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	testutil.ApplyDownMigrationsFrom(t, db, 5)

	for _, relation := range []string{
		"confirmation_policies",
		"confirmation_policy_heads",
		"chain_transactions",
		"idx_chain_events_chain_transaction",
	} {
		var exists bool
		if err := db.Raw("SELECT to_regclass(?) IS NOT NULL", "public."+relation).Scan(&exists).Error; err != nil {
			t.Fatalf("inspect relation %s after down migration: %v", relation, err)
		}
		if exists {
			t.Fatalf("relation %s still exists after down migration", relation)
		}
	}

	var eventReferenceColumnExists bool
	if err := db.Raw(`
		SELECT EXISTS (
			SELECT 1
			FROM information_schema.columns
			WHERE table_schema = current_schema()
			  AND table_name = 'chain_events'
			  AND column_name = 'chain_transaction_id'
		)
	`).Scan(&eventReferenceColumnExists).Error; err != nil {
		t.Fatalf("inspect chain event transaction reference after down migration: %v", err)
	}
	if eventReferenceColumnExists {
		t.Fatal("chain_events.chain_transaction_id still exists after down migration")
	}

	var chainEventsExist bool
	if err := db.Raw("SELECT to_regclass('public.chain_events') IS NOT NULL").Scan(&chainEventsExist).Error; err != nil {
		t.Fatalf("inspect chain_events after down migration: %v", err)
	}
	if !chainEventsExist {
		t.Fatal("confirmation down migration removed chain_events")
	}

	testutil.ApplyUpMigrationsFrom(t, db, 5)

	blockchainID := seedConfirmationBlockchain(t, db, "confirmation-roundtrip", "TESTNET")
	policyID := uuid.New()
	required := int64(2)
	createConfirmationPolicy(t, db, policyID, blockchainID, 1, models.ConfirmationPolicyModeCount, &required, nil)
	tx := newDetectedCountTransaction(blockchainID, policyID, 1, 2, "roundtrip-transaction")
	if err := db.Omit(clause.Associations).Create(&tx).Error; err != nil {
		t.Fatalf("create confirmation transaction after migration round trip: %v", err)
	}
}

func readConfirmationPersistenceMigration(t *testing.T, name string) []byte {
	t.Helper()

	_, sourceFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate confirmation persistence test source")
	}
	path := filepath.Join(filepath.Dir(sourceFile), "..", "..", "migrations", name)
	migration, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read confirmation persistence migration %s: %v", name, err)
	}
	return migration
}

func confirmationPersistencePtr[T any](value T) *T {
	return &value
}
