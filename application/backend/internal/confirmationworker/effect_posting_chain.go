package confirmationworker

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func validateChainEffectPostingRoot(
	root models.ProjectAssetPosting,
	account models.ProjectAssetAccount,
	effect confirmedEffectRow,
	direction models.ProjectAssetPostingDirection,
	role models.ProjectAssetPostingRole,
	amount ledger.ExactAmount,
) error {
	if root.ChainEffectID == nil || *root.ChainEffectID != effect.EffectID ||
		root.ProjectAssetAccountID != account.ID || root.ProjectID != effect.ProjectID ||
		root.BlockchainID != effect.BlockchainID || root.ChainAssetID != effect.ChainAssetID ||
		root.Direction != direction || root.Role != role ||
		root.SourceType != models.ProjectAssetPostingSourceChainEffect ||
		root.Amount.Cmp(amount) != 0 || root.RawAmount != amount.String() {
		return errors.New("confirmed chain effect conflicts with its immutable posting root")
	}
	return nil
}

func appendChainEffectCycleAudit(
	tx *gorm.DB,
	workerID string,
	projectID, transactionID uuid.UUID,
	txHash string,
	inclusionBlockHash *string,
	action, reason string,
	now time.Time,
) (uuid.UUID, error) {
	metadata := map[string]string{
		"reason": reason, "chain_transaction_id": transactionID.String(), "tx_hash": txHash,
	}
	if inclusionBlockHash != nil {
		metadata["inclusion_block_hash"] = *inclusionBlockHash
	}
	encoded, _ := json.Marshal(metadata)
	auditID := uuid.New()
	audit := models.AuditEvent{
		ID: auditID, ProjectID: &projectID, ActorType: models.AuditActorTypeWorker,
		ActorID: workerID, Action: action, TargetType: "chain_transaction",
		TargetID: transactionID.String(), Metadata: datatypes.JSON(encoded),
		OccurredAt: now, CreatedAt: now,
	}
	if err := tx.Omit(clause.Associations).Create(&audit).Error; err != nil {
		return uuid.Nil, fmt.Errorf("append chain effect cycle audit: %w", err)
	}
	return auditID, nil
}

func appendExactPostingReversal(
	tx *gorm.DB,
	workerID string,
	leaf models.ProjectAssetPosting,
	auditID uuid.UUID,
	now time.Time,
) error {
	direction := models.ProjectAssetPostingDirectionCredit
	if leaf.Direction == models.ProjectAssetPostingDirectionCredit {
		direction = models.ProjectAssetPostingDirectionDebit
	}
	reversal := models.ProjectAssetPosting{
		ID: uuid.New(), ProjectAssetAccountID: leaf.ProjectAssetAccountID,
		ProjectID: leaf.ProjectID, BlockchainID: leaf.BlockchainID, ChainAssetID: leaf.ChainAssetID,
		Direction: direction, Amount: leaf.Amount, RawAmount: leaf.Amount.String(),
		Role: models.ProjectAssetPostingRoleReversal, SourceType: models.ProjectAssetPostingSourceReversal,
		AuditEventID: &auditID, ReversesPostingID: &leaf.ID,
		CreatedBy: workerID, EffectiveAt: now, CreatedAt: now,
	}
	return tx.Omit(clause.Associations).Create(&reversal).Error
}
