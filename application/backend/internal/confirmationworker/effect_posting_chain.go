package confirmationworker

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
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
		root.ProjectAssetAccountID != account.ID ||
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
	transactionID uuid.UUID,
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
		ID: auditID, ActorType: models.AuditActorTypeWorker,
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
	return appendExactPostingReversals(tx, workerID, []models.ProjectAssetPosting{leaf}, auditID, now)
}

// Rows per multi-row statement: a dust payment's postings go in a few statements, not one per effect.
const postingChunk = 1000

func appendExactPostingReversals(
	tx *gorm.DB,
	workerID string,
	leaves []models.ProjectAssetPosting,
	auditID uuid.UUID,
	now time.Time,
) error {
	reversals := make([]models.ProjectAssetPosting, len(leaves))
	for index, leaf := range leaves {
		direction := models.ProjectAssetPostingDirectionCredit
		if leaf.Direction == models.ProjectAssetPostingDirectionCredit {
			direction = models.ProjectAssetPostingDirectionDebit
		}
		reversals[index] = models.ProjectAssetPosting{
			ID: uuid.New(), ProjectAssetAccountID: leaf.ProjectAssetAccountID,
			BlockchainID: leaf.BlockchainID, ChainAssetID: leaf.ChainAssetID,
			Direction: direction, Amount: leaf.Amount, RawAmount: leaf.Amount.String(),
			Role: models.ProjectAssetPostingRoleReversal, SourceType: models.ProjectAssetPostingSourceReversal,
			AuditEventID: &auditID, ReversesPostingID: &leaves[index].ID,
			CreatedBy: workerID, EffectiveAt: now, CreatedAt: now,
		}
	}
	return tx.Omit(clause.Associations).CreateInBatches(&reversals, postingChunk).Error
}

// Each posting's reversal chain locked to its leaf, one statement per depth; keyed by the posting's id. A chain grows
// two links each time a reorg takes its effect back and it confirms again, so only a cycle is refused, never a length.
func lockPostingChainLeaves(
	tx *gorm.DB, roots []models.ProjectAssetPosting,
) (map[uuid.UUID]models.ProjectAssetPosting, error) {
	leaves := make(map[uuid.UUID]models.ProjectAssetPosting, len(roots))
	rootOf := make(map[uuid.UUID]uuid.UUID, len(roots))
	walked := make(map[uuid.UUID]bool, len(roots))
	for _, root := range roots {
		leaves[root.ID], rootOf[root.ID], walked[root.ID] = root, root.ID, true
	}
	for len(rootOf) > 0 {
		next := make(map[uuid.UUID]uuid.UUID)
		for chunk := range slices.Chunk(slices.Collect(maps.Keys(rootOf)), postingChunk) {
			var children []models.ProjectAssetPosting
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
				Where("reverses_posting_id IN ?", chunk).Order("id").Find(&children).Error; err != nil {
				return nil, fmt.Errorf("load outbound settlement reversal chain: %w", err)
			}
			for _, child := range children {
				if walked[child.ID] {
					return nil, fmt.Errorf("posting %s is reached twice in its own reversal chain: a cycle", child.ID)
				}
				walked[child.ID] = true
				root := rootOf[*child.ReversesPostingID]
				leaves[root], next[child.ID] = child, root
			}
		}
		rootOf = next
	}
	return leaves, nil
}
