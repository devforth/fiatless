package confirmationworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	outboundCanonicalReorgReason        = "canonical_chain_reorg"
	outboundCanonicalReorgAccountReason = "outbound_canonical_reorg"
	// outboundEVMProtocol is the one signed_transaction_intents.protocol value
	// that owns an EVM nonce allocation. It is the only place this lane branches
	// on a family: everything else about an orphaned outbound transaction —
	// the reversal, the fences, the generation — is identical on every chain.
	outboundEVMProtocol = "evm"
)

type outboundCanonicalReorgCandidate struct {
	WithdrawalID              uuid.UUID               `gorm:"column:withdrawal_id"`
	ProjectID                 uuid.UUID               `gorm:"column:project_id"`
	BlockchainID              uuid.UUID               `gorm:"column:blockchain_id"`
	ChainAssetID              uuid.UUID               `gorm:"column:chain_asset_id"`
	WithdrawalStatus          models.WithdrawalStatus `gorm:"column:withdrawal_status"`
	ChainTransactionID        uuid.UUID               `gorm:"column:chain_transaction_id"`
	TxHash                    string                  `gorm:"column:tx_hash"`
	SignedTransactionIntentID uuid.UUID               `gorm:"column:signed_transaction_intent_id"`
	Protocol                  string                  `gorm:"column:protocol"`
	// EVMNonceAllocationID is uuid.Nil off EIP-155, where the column is NULL.
	// google/uuid scans a NULL into the zero value without error, so the two are
	// indistinguishable here on purpose: the database is the referee, and its
	// insert guard refuses any case whose allocation is not exactly the intent's.
	EVMNonceAllocationID uuid.UUID `gorm:"column:evm_nonce_allocation_id"`
	// SigningGeneration is the matched intent's own attempt number. Every lane
	// writes it into withdrawal_reservations.generation in the same transaction
	// that writes the intent, so it is the only key that says which holds paid
	// for THIS signed transaction. A re-signed withdrawal keeps every earlier
	// generation's rows forever, and reading across all of them is what made a
	// second-attempt payment unprojectable.
	SigningGeneration        int64                        `gorm:"column:signing_generation"`
	FormerTransactionState   models.ChainTransactionState `gorm:"column:former_transaction_state"`
	FormerInclusionBlockID   uuid.UUID                    `gorm:"column:former_inclusion_block_id"`
	FormerInclusionPosition  int64                        `gorm:"column:former_inclusion_position"`
	FormerInclusionBlockHash string                       `gorm:"column:former_inclusion_block_hash"`
}

type outboundCanonicalReorgReservation struct {
	ProjectAssetAccountID uuid.UUID                           `gorm:"column:project_asset_account_id"`
	ProjectID             uuid.UUID                           `gorm:"column:project_id"`
	BlockchainID          uuid.UUID                           `gorm:"column:blockchain_id"`
	ChainAssetID          uuid.UUID                           `gorm:"column:chain_asset_id"`
	Purpose               models.WithdrawalReservationPurpose `gorm:"column:purpose"`
	Status                models.WithdrawalReservationStatus  `gorm:"column:status"`
}

// projectOutboundCanonicalReorg creates the fail-closed overlay while the live
// scanner still owns its reorg transaction. Terminal withdrawal, reservation,
// nonce and posting rows remain immutable; only accounts and append-only
// reversal evidence change.
func (p *Processor) projectOutboundCanonicalReorg(
	ctx context.Context,
	tx *gorm.DB,
	transactionID uuid.UUID,
	now time.Time,
) error {
	candidate, found, err := loadOutboundCanonicalReorgCandidate(ctx, tx, transactionID)
	if err != nil || !found {
		return err
	}
	if err := ensureOutboundReorgVisibility(tx, candidate, now); err != nil {
		return err
	}

	var existing models.OutboundCanonicalReorgCase
	existingResult := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("withdrawal_id = ? AND status <> ?", candidate.WithdrawalID, models.OutboundCanonicalReorgStatusResolved).
		First(&existing)
	if existingResult.Error == nil {
		if existing.ChainTransactionID != candidate.ChainTransactionID ||
			existing.FormerInclusionBlockHash != candidate.FormerInclusionBlockHash ||
			existing.TxHash != candidate.TxHash {
			return errors.New("outbound canonical reorg case conflicts with current reverted evidence")
		}
		return nil
	}
	if !errors.Is(existingResult.Error, gorm.ErrRecordNotFound) {
		return fmt.Errorf("load active outbound canonical reorg case: %w", existingResult.Error)
	}

	generation, err := nextOutboundCanonicalReorgGeneration(tx, candidate.WithdrawalID)
	if err != nil {
		return err
	}
	caseID := uuid.New()
	auditID, err := appendOutboundCanonicalReorgAudit(tx, p.workerID, candidate, caseID, generation, now)
	if err != nil {
		return err
	}
	reorgCase := models.OutboundCanonicalReorgCase{
		ID: caseID, WithdrawalID: candidate.WithdrawalID, ProjectID: candidate.ProjectID,
		BlockchainID: candidate.BlockchainID, ChainAssetID: candidate.ChainAssetID,
		ChainTransactionID:        candidate.ChainTransactionID,
		SignedTransactionIntentID: candidate.SignedTransactionIntentID,
		EVMNonceAllocationID:      candidate.EVMNonceAllocationID,
		Generation:                generation, Status: models.OutboundCanonicalReorgStatusOpen,
		TxHash: candidate.TxHash, FormerWithdrawalStatus: candidate.WithdrawalStatus,
		FormerTransactionState:   candidate.FormerTransactionState,
		FormerInclusionBlockID:   candidate.FormerInclusionBlockID,
		FormerInclusionPosition:  candidate.FormerInclusionPosition,
		FormerInclusionBlockHash: candidate.FormerInclusionBlockHash,
		ReasonCode:               outboundCanonicalReorgReason, AuditEventID: &auditID,
		DetectedAt: now, CreatedAt: now, UpdatedAt: now,
	}
	// The nonce column is left out of the INSERT entirely off EIP-155 rather than
	// written as the zero UUID: it carries a foreign key, and a zero would be
	// refused as a reference to an allocation that does not exist. Omitting it
	// takes the column's NULL default, which is what the pairing rule wants.
	omitted := []string{clause.Associations}
	if candidate.EVMNonceAllocationID == uuid.Nil {
		omitted = append(omitted, "EVMNonceAllocationID")
	}
	if err := tx.Omit(omitted...).Create(&reorgCase).Error; err != nil {
		return fmt.Errorf("insert outbound canonical reorg case: %w", err)
	}

	reservations, err := loadOutboundCanonicalReorgReservations(tx, candidate)
	if err != nil {
		return err
	}
	if err := freezeOutboundCanonicalReorgAccounts(tx, reorgCase, reservations, now); err != nil {
		return err
	}
	if err := reverseOutboundCanonicalSettlementTips(tx, p.workerID, reorgCase, auditID, now); err != nil {
		return err
	}
	return appendOutboundCanonicalReorgEvent(tx, reorgCase, "withdrawal.reorg_detected", "reconciliation_required", now)
}

func loadOutboundCanonicalReorgCandidate(
	ctx context.Context,
	tx *gorm.DB,
	transactionID uuid.UUID,
) (outboundCanonicalReorgCandidate, bool, error) {
	var candidate outboundCanonicalReorgCandidate
	result := tx.WithContext(ctx).Raw(`
		SELECT withdrawal.id AS withdrawal_id,
		       withdrawal.project_id,
		       withdrawal.blockchain_id,
		       withdrawal.chain_asset_id,
		       withdrawal.status AS withdrawal_status,
		       transaction.id AS chain_transaction_id,
		       transaction.tx_hash,
		       intent.id AS signed_transaction_intent_id,
		       intent.protocol,
		       intent.evm_nonce_allocation_id,
		       intent.signing_generation,
		       CASE
		         WHEN transaction.confirmed_at IS NOT NULL THEN 'confirmed'
		         ELSE 'detected'
		       END AS former_transaction_state,
		       inclusion.block_id AS former_inclusion_block_id,
		       inclusion.block_position AS former_inclusion_position,
		       inclusion.block_hash AS former_inclusion_block_hash
		  FROM chain_transactions transaction
		  JOIN signed_transaction_intents intent
		    ON intent.blockchain_id = transaction.blockchain_id
		   AND intent.tx_hash = transaction.tx_hash
		  JOIN withdrawals withdrawal
		    ON withdrawal.id = intent.withdrawal_id
		   AND withdrawal.project_id = intent.project_id
		   AND withdrawal.blockchain_id = intent.blockchain_id
		   AND withdrawal.chain_asset_id = intent.chain_asset_id
		  JOIN LATERAL (
		       SELECT event.block_id, event.block_position, event.block_hash
		         FROM chain_events event
		        WHERE event.chain_transaction_id = transaction.id
		          AND event.blockchain_id = transaction.blockchain_id
		          AND event.status = 'canonical'
		          AND event.block_id IS NOT NULL
		          AND event.block_position IS NOT NULL
		          AND event.block_hash IS NOT NULL
		        ORDER BY event.block_position DESC, event.id
		        LIMIT 1
		  ) inclusion ON TRUE
		 WHERE transaction.id = ?
		   AND transaction.state = 'reverted'
		   AND withdrawal.status IN ('broadcast', 'confirming', 'confirmed', 'failed')
		   AND (
		       withdrawal.chain_transaction_id = transaction.id OR
		       (withdrawal.status = 'broadcast' AND withdrawal.chain_transaction_id IS NULL)
		   )
		 FOR UPDATE OF withdrawal
	`, transactionID).Scan(&candidate)
	if result.Error != nil {
		return outboundCanonicalReorgCandidate{}, false, fmt.Errorf("load reverted outbound withdrawal: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return outboundCanonicalReorgCandidate{}, false, nil
	}
	if candidate.WithdrawalID == uuid.Nil || candidate.ProjectID == uuid.Nil ||
		candidate.BlockchainID == uuid.Nil || candidate.ChainAssetID == uuid.Nil ||
		candidate.ChainTransactionID == uuid.Nil || candidate.SignedTransactionIntentID == uuid.Nil ||
		!validOutboundReorgNonceEvidence(candidate) || candidate.SigningGeneration <= 0 ||
		candidate.FormerInclusionBlockID == uuid.Nil ||
		candidate.FormerInclusionPosition < 0 || strings.TrimSpace(candidate.FormerInclusionBlockHash) == "" ||
		strings.TrimSpace(candidate.TxHash) == "" {
		return outboundCanonicalReorgCandidate{}, false, errors.New("reverted outbound withdrawal evidence is incomplete")
	}
	return candidate, true, nil
}

// validOutboundReorgNonceEvidence enforces the nonce pairing this lane used to
// get for free from `intent.protocol = 'evm'`.
//
// The plain `== uuid.Nil` test it replaced is what made the lane EVM-only even
// after the query stopped saying so: off EIP-155 the column is NULL, which scans
// to the zero UUID, and the old test read that as missing evidence and refused
// every Tron, Solana, XRPL and Bitcoin withdrawal as "incomplete".
func validOutboundReorgNonceEvidence(candidate outboundCanonicalReorgCandidate) bool {
	if candidate.Protocol == outboundEVMProtocol {
		return candidate.EVMNonceAllocationID != uuid.Nil
	}
	// A nonce off EIP-155 is not merely unused, it is evidence of another
	// withdrawal's allocation having been picked up by the join.
	return strings.TrimSpace(candidate.Protocol) != "" &&
		candidate.EVMNonceAllocationID == uuid.Nil
}

func ensureOutboundReorgVisibility(tx *gorm.DB, candidate outboundCanonicalReorgCandidate, now time.Time) error {
	role := models.ProjectChainTransactionRole{
		ProjectID: candidate.ProjectID, ChainTransactionID: candidate.ChainTransactionID,
		BlockchainID: candidate.BlockchainID, Role: models.ProjectTransactionSourceWithdrawal,
		CreatedAt: now,
	}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Omit(clause.Associations).Create(&role).Error; err != nil {
		return fmt.Errorf("link reverted outbound transaction visibility: %w", err)
	}
	return nil
}

func nextOutboundCanonicalReorgGeneration(tx *gorm.DB, withdrawalID uuid.UUID) (int64, error) {
	var row struct {
		Generation int64 `gorm:"column:generation"`
	}
	if err := tx.Raw(`
		SELECT COALESCE(MAX(generation), 0) + 1 AS generation
		  FROM outbound_canonical_reorg_cases
		 WHERE withdrawal_id = ?
	`, withdrawalID).Scan(&row).Error; err != nil {
		return 0, fmt.Errorf("load outbound canonical reorg generation: %w", err)
	}
	if row.Generation <= 0 {
		return 0, errors.New("invalid outbound canonical reorg generation")
	}
	return row.Generation, nil
}

func appendOutboundCanonicalReorgAudit(
	tx *gorm.DB,
	workerID string,
	candidate outboundCanonicalReorgCandidate,
	caseID uuid.UUID,
	generation int64,
	now time.Time,
) (uuid.UUID, error) {
	auditID := uuid.New()
	metadata, _ := json.Marshal(map[string]any{
		"reason": outboundCanonicalReorgReason, "case_id": caseID.String(),
		"chain_transaction_id":        candidate.ChainTransactionID.String(),
		"former_inclusion_block_hash": candidate.FormerInclusionBlockHash,
		"generation":                  generation,
	})
	audit := models.AuditEvent{
		ID: auditID, ProjectID: &candidate.ProjectID, ActorType: models.AuditActorTypeWorker,
		ActorID: workerID, Action: "withdrawal.canonical_reorg_detected",
		TargetType: "withdrawal", TargetID: candidate.WithdrawalID.String(),
		Metadata: datatypes.JSON(metadata), OccurredAt: now, CreatedAt: now,
	}
	if err := tx.Omit(clause.Associations).Create(&audit).Error; err != nil {
		return uuid.Nil, fmt.Errorf("append outbound canonical reorg audit: %w", err)
	}
	return auditID, nil
}

func loadOutboundCanonicalReorgReservations(
	tx *gorm.DB,
	candidate outboundCanonicalReorgCandidate,
) ([]outboundCanonicalReorgReservation, error) {
	var rows []outboundCanonicalReorgReservation
	if err := tx.Raw(`
		SELECT reservation.project_asset_account_id,
		       reservation.project_id,
		       reservation.blockchain_id,
		       reservation.chain_asset_id,
		       reservation.purpose,
		       reservation.status
		  FROM withdrawal_reservations reservation
		 WHERE reservation.withdrawal_id = ?
		   AND reservation.project_id = ?
		   AND reservation.blockchain_id = ?
		   AND reservation.generation = ?
		 ORDER BY reservation.project_asset_account_id, reservation.purpose
	`, candidate.WithdrawalID, candidate.ProjectID, candidate.BlockchainID,
		candidate.SigningGeneration).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("load outbound canonical reorg reservations: %w", err)
	}
	seen := map[models.WithdrawalReservationPurpose]bool{}
	for _, row := range rows {
		if row.ProjectAssetAccountID == uuid.Nil || row.ProjectID != candidate.ProjectID ||
			row.BlockchainID != candidate.BlockchainID || row.ChainAssetID == uuid.Nil ||
			seen[row.Purpose] {
			return nil, errors.New("outbound canonical reorg reservation evidence conflicts")
		}
		seen[row.Purpose] = true
	}
	// Rent is optional because it is spent only when the payment had to open the
	// destination's token account; the other two are what a transfer always
	// costs, so their absence means this generation's holds are not all here.
	if !seen[models.WithdrawalReservationPurposePrincipal] ||
		!seen[models.WithdrawalReservationPurposeNetworkFee] {
		return nil, errors.New("outbound canonical reorg reservation purposes are incomplete")
	}
	return rows, nil
}

func freezeOutboundCanonicalReorgAccounts(
	tx *gorm.DB,
	reorgCase models.OutboundCanonicalReorgCase,
	reservations []outboundCanonicalReorgReservation,
	now time.Time,
) error {
	ids := make([]uuid.UUID, 0, len(reservations))
	seen := make(map[uuid.UUID]bool, len(reservations))
	for _, reservation := range reservations {
		if !seen[reservation.ProjectAssetAccountID] {
			seen[reservation.ProjectAssetAccountID] = true
			ids = append(ids, reservation.ProjectAssetAccountID)
		}
	}
	var accounts []models.ProjectAssetAccount
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("id IN ?", ids).Order("id").Find(&accounts).Error; err != nil {
		return fmt.Errorf("lock outbound canonical reorg accounts: %w", err)
	}
	if len(accounts) != len(ids) {
		return errors.New("outbound canonical reorg account set is incomplete")
	}
	for _, account := range accounts {
		switch account.Status {
		case models.ProjectAssetAccountStatusActive:
			result := tx.Model(&models.ProjectAssetAccount{}).
				Where("id = ? AND status = 'active' AND lock_version = ?", account.ID, account.LockVersion).
				Updates(map[string]any{
					"status":             models.ProjectAssetAccountStatusFrozen,
					"status_reason_code": outboundCanonicalReorgAccountReason,
					"lock_version":       account.LockVersion + 1,
					"updated_at":         now,
				})
			if result.Error != nil {
				return fmt.Errorf("freeze outbound canonical reorg account: %w", result.Error)
			}
			if result.RowsAffected != 1 {
				return errors.New("outbound canonical reorg account changed concurrently")
			}
		case models.ProjectAssetAccountStatusFrozen:
			if account.StatusReasonCode == nil || *account.StatusReasonCode != outboundCanonicalReorgAccountReason {
				return errors.New("outbound canonical reorg account is frozen by another safety owner")
			}
		default:
			return errors.New("outbound canonical reorg cannot fence a closed account")
		}
	}
	for _, reservation := range reservations {
		fence := models.OutboundCanonicalReorgAccountFence{
			CaseID: reorgCase.ID, ProjectAssetAccountID: reservation.ProjectAssetAccountID,
			ProjectID: reservation.ProjectID, BlockchainID: reservation.BlockchainID,
			ChainAssetID: reservation.ChainAssetID,
			Purpose:      models.OutboundCanonicalReorgAccountPurpose(reservation.Purpose), CreatedAt: now,
		}
		if err := tx.Omit(clause.Associations).Create(&fence).Error; err != nil {
			return fmt.Errorf("insert outbound canonical reorg account fence: %w", err)
		}
	}
	return nil
}

func reverseOutboundCanonicalSettlementTips(
	tx *gorm.DB,
	workerID string,
	reorgCase models.OutboundCanonicalReorgCase,
	auditID uuid.UUID,
	now time.Time,
) error {
	var roots []models.ProjectAssetPosting
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("withdrawal_id = ? AND source_type = 'withdrawal_settlement'", reorgCase.WithdrawalID).
		Order("role, id").Find(&roots).Error; err != nil {
		return fmt.Errorf("load outbound canonical settlement roots: %w", err)
	}
	if err := validOutboundCanonicalSettlementRootShape(reorgCase.FormerWithdrawalStatus, roots); err != nil {
		return err
	}
	for _, root := range roots {
		leaf, err := lockPostingChainLeaf(tx, root)
		if err != nil {
			return err
		}
		if leaf.Direction != models.ProjectAssetPostingDirectionDebit {
			return errors.New("outbound canonical settlement chain is not currently debited")
		}
		reversal := models.ProjectAssetPosting{
			ID: uuid.New(), ProjectAssetAccountID: leaf.ProjectAssetAccountID,
			ProjectID: leaf.ProjectID, BlockchainID: leaf.BlockchainID, ChainAssetID: leaf.ChainAssetID,
			Direction: models.ProjectAssetPostingDirectionCredit,
			Amount:    leaf.Amount, RawAmount: leaf.Amount.String(),
			Role: models.ProjectAssetPostingRoleReversal, SourceType: models.ProjectAssetPostingSourceReversal,
			AuditEventID: &auditID, ReversesPostingID: &leaf.ID,
			CreatedBy: workerID, EffectiveAt: now, CreatedAt: now,
		}
		if err := tx.Omit(clause.Associations).Create(&reversal).Error; err != nil {
			return fmt.Errorf("insert outbound canonical orphan reversal: %w", err)
		}
		link := models.OutboundCanonicalReorgPostingLink{
			CaseID: reorgCase.ID, PostingID: reversal.ID,
			Role: models.OutboundCanonicalReorgPostingRoleOrphanReversal, CreatedAt: now,
		}
		if err := tx.Omit(clause.Associations).Create(&link).Error; err != nil {
			return fmt.Errorf("link outbound canonical orphan reversal: %w", err)
		}
	}
	return nil
}

// validOutboundCanonicalSettlementRootShape states what a settled withdrawal
// may have debited, by role rather than by a count.
//
// The count it replaced was two, which is what a native transfer costs. An SPL
// payment that had to open the destination's token account debits a third root
// for the rent, and a hard-coded two turned that ordinary payment into a
// projection error inside the scanner's rollback transaction — so the chain
// could not rewind past it at all.
func validOutboundCanonicalSettlementRootShape(
	status models.WithdrawalStatus,
	roots []models.ProjectAssetPosting,
) error {
	seen := map[models.ProjectAssetPostingRole]bool{}
	for _, root := range roots {
		if seen[root.Role] {
			return errors.New("outbound canonical settlement roots repeat a role")
		}
		seen[root.Role] = true
	}
	switch status {
	case models.WithdrawalStatusBroadcast, models.WithdrawalStatusConfirming:
		if len(roots) != 0 {
			return errors.New("outbound canonical settlement root set conflicts with withdrawal status")
		}
	case models.WithdrawalStatusConfirmed:
		// Rent is optional; the other two are not. The count then excludes any
		// other role, because the roles above are already known to be distinct.
		wanted := 2
		if seen[models.ProjectAssetPostingRoleRent] {
			wanted = 3
		}
		if !seen[models.ProjectAssetPostingRolePrincipal] ||
			!seen[models.ProjectAssetPostingRoleNetworkFee] || len(roots) != wanted {
			return errors.New("outbound canonical settlement root set conflicts with withdrawal status")
		}
	case models.WithdrawalStatusFailed:
		// A failed transaction paid its fee and nothing else: the principal was
		// released, and an account creation in the same transaction failed too.
		if len(roots) != 1 || !seen[models.ProjectAssetPostingRoleNetworkFee] {
			return errors.New("outbound canonical settlement root set conflicts with withdrawal status")
		}
	default:
		return errors.New("unsupported outbound canonical reorg withdrawal status")
	}
	return nil
}

func lockPostingChainLeaf(tx *gorm.DB, root models.ProjectAssetPosting) (models.ProjectAssetPosting, error) {
	leaf := root
	for depth := 0; depth < 64; depth++ {
		var child models.ProjectAssetPosting
		result := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("reverses_posting_id = ?", leaf.ID).First(&child)
		if errors.Is(result.Error, gorm.ErrRecordNotFound) {
			return leaf, nil
		}
		if result.Error != nil {
			return models.ProjectAssetPosting{}, fmt.Errorf("load outbound settlement reversal chain: %w", result.Error)
		}
		leaf = child
	}
	return models.ProjectAssetPosting{}, errors.New("outbound settlement reversal chain exceeds safety depth")
}

// withdrawalPrincipalAmounts names what a withdrawal moves, in the same shape
// the deposit-side `transaction.confirmed` payload and the lifecycle events use.
// A reorg outcome is a terminal restatement — `reconfirmed` and `refailed` are
// the final word on whether the customer was paid — so it has to carry the
// number rather than send the merchant back to the API for it.
func withdrawalPrincipalAmounts(
	tx *gorm.DB, withdrawalID, chainAssetID uuid.UUID,
) ([]map[string]string, error) {
	var amount string
	result := tx.Raw("SELECT raw_amount FROM withdrawals WHERE id = ?", withdrawalID).Scan(&amount)
	if result.Error != nil {
		return nil, fmt.Errorf("load withdrawal amount for outbox: %w", result.Error)
	}
	if result.RowsAffected != 1 || strings.TrimSpace(amount) == "" {
		return nil, errors.New("withdrawal outbox event has no exact amount")
	}
	return []map[string]string{{
		"chain_asset_id": chainAssetID.String(),
		"amount":         amount,
	}}, nil
}

func appendOutboundCanonicalReorgEvent(
	tx *gorm.DB,
	reorgCase models.OutboundCanonicalReorgCase,
	eventType string,
	effectiveStatus string,
	now time.Time,
) error {
	amounts, err := withdrawalPrincipalAmounts(tx, reorgCase.WithdrawalID, reorgCase.ChainAssetID)
	if err != nil {
		return err
	}
	payload, _ := json.Marshal(map[string]any{
		"withdrawal_id":  reorgCase.WithdrawalID.String(),
		"network_id":     reorgCase.BlockchainID.String(),
		"transaction_id": reorgCase.ChainTransactionID.String(),
		"tx_hash":        reorgCase.TxHash, "status": effectiveStatus,
		"last_settled_status":         string(reorgCase.FormerWithdrawalStatus),
		"generation":                  reorgCase.Generation,
		"former_inclusion_block_hash": reorgCase.FormerInclusionBlockHash,
		"amounts":                     amounts,
	})
	keyEvent := strings.TrimPrefix(eventType, "withdrawal.")
	record := models.OutboxEvent{
		ID: uuid.New(), ProjectID: &reorgCase.ProjectID,
		DeduplicationKey: "withdrawal:" + reorgCase.WithdrawalID.String() + ":" + keyEvent + ":" +
			fmt.Sprintf("%d", reorgCase.Generation) + ":" + reorgCase.FormerInclusionBlockHash,
		EventType: eventType, AggregateType: "withdrawal", AggregateID: reorgCase.WithdrawalID.String(),
		SchemaVersion: 1, Payload: datatypes.JSON(payload), OccurredAt: now, AvailableAt: now, CreatedAt: now,
	}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Omit(clause.Associations).Create(&record).Error; err != nil {
		return fmt.Errorf("append outbound canonical reorg event: %w", err)
	}
	return nil
}

func (p *Processor) resolveOutboundCanonicalReorg(
	ctx context.Context,
	tx *gorm.DB,
	transaction *models.ChainTransaction,
	now time.Time,
) error {
	if transaction == nil || transaction.ID == uuid.Nil || transaction.InclusionBlockHash == nil ||
		strings.TrimSpace(*transaction.InclusionBlockHash) == "" {
		return errors.New("confirmed outbound canonical reorg resolution lacks inclusion evidence")
	}
	var reorgCase models.OutboundCanonicalReorgCase
	result := tx.WithContext(ctx).Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("chain_transaction_id = ? AND status IN ?", transaction.ID, []models.OutboundCanonicalReorgStatus{
			models.OutboundCanonicalReorgStatusOpen, models.OutboundCanonicalReorgStatusReappeared,
		}).Order("generation DESC").First(&reorgCase)
	if errors.Is(result.Error, gorm.ErrRecordNotFound) {
		return nil
	}
	if result.Error != nil {
		return fmt.Errorf("load outbound canonical reorg resolution case: %w", result.Error)
	}
	if transaction.TxHash != reorgCase.TxHash || transaction.Succeeded == nil {
		return errors.New("confirmed outbound canonical reorg evidence conflicts with immutable case")
	}
	if reorgCase.FormerWithdrawalStatus == models.WithdrawalStatusConfirmed && !*transaction.Succeeded {
		return errors.New("reappeared outbound transaction outcome conflicts with confirmed withdrawal")
	}
	if reorgCase.FormerWithdrawalStatus == models.WithdrawalStatusFailed && *transaction.Succeeded {
		return errors.New("reappeared outbound transaction outcome conflicts with failed withdrawal")
	}

	if reorgCase.Status == models.OutboundCanonicalReorgStatusOpen {
		update := tx.Model(&models.OutboundCanonicalReorgCase{}).
			Where("id = ? AND status = 'open'", reorgCase.ID).
			Updates(map[string]any{
				"status":        models.OutboundCanonicalReorgStatusReappeared,
				"reappeared_at": now, "updated_at": now,
			})
		if update.Error != nil {
			return fmt.Errorf("mark outbound canonical transaction reappeared: %w", update.Error)
		}
		if update.RowsAffected != 1 {
			return errors.New("outbound canonical reorg case changed concurrently")
		}
		reorgCase.Status = models.OutboundCanonicalReorgStatusReappeared
		reorgCase.ReappearedAt = &now
	}

	auditID, err := appendOutboundCanonicalReappearanceAudit(tx, p.workerID, reorgCase, *transaction.InclusionBlockHash, now)
	if err != nil {
		return err
	}
	if err := redebitOutboundCanonicalReorgPostings(tx, p.workerID, reorgCase, auditID, now); err != nil {
		return err
	}
	update := tx.Model(&models.OutboundCanonicalReorgCase{}).
		Where("id = ? AND status = 'reappeared'", reorgCase.ID).
		Updates(map[string]any{
			"status":      models.OutboundCanonicalReorgStatusResolved,
			"resolved_at": now, "updated_at": now,
		})
	if update.Error != nil {
		return fmt.Errorf("resolve outbound canonical reorg case: %w", update.Error)
	}
	if update.RowsAffected != 1 {
		return errors.New("outbound canonical reorg resolution changed concurrently")
	}
	if err := unfreezeResolvedOutboundCanonicalReorgAccounts(tx, reorgCase.ID, now); err != nil {
		return err
	}

	eventType := "withdrawal.reorg_resolved"
	if reorgCase.FormerWithdrawalStatus == models.WithdrawalStatusConfirmed {
		eventType = "withdrawal.reconfirmed"
	} else if reorgCase.FormerWithdrawalStatus == models.WithdrawalStatusFailed {
		eventType = "withdrawal.refailed"
	}
	reorgCase.Status = models.OutboundCanonicalReorgStatusResolved
	reorgCase.ResolvedAt = &now
	return appendOutboundCanonicalResolutionEvent(tx, reorgCase, eventType, *transaction.InclusionBlockHash, now)
}

func appendOutboundCanonicalReappearanceAudit(
	tx *gorm.DB,
	workerID string,
	reorgCase models.OutboundCanonicalReorgCase,
	blockHash string,
	now time.Time,
) (uuid.UUID, error) {
	auditID := uuid.New()
	metadata, _ := json.Marshal(map[string]any{
		"case_id": reorgCase.ID.String(), "generation": reorgCase.Generation,
		"chain_transaction_id": reorgCase.ChainTransactionID.String(),
		"inclusion_block_hash": blockHash,
	})
	audit := models.AuditEvent{
		ID: auditID, ProjectID: &reorgCase.ProjectID, ActorType: models.AuditActorTypeWorker,
		ActorID: workerID, Action: "withdrawal.canonical_reorg_resolved",
		TargetType: "withdrawal", TargetID: reorgCase.WithdrawalID.String(),
		Metadata: datatypes.JSON(metadata), OccurredAt: now, CreatedAt: now,
	}
	if err := tx.Omit(clause.Associations).Create(&audit).Error; err != nil {
		return uuid.Nil, fmt.Errorf("append outbound canonical reappearance audit: %w", err)
	}
	return auditID, nil
}

func redebitOutboundCanonicalReorgPostings(
	tx *gorm.DB,
	workerID string,
	reorgCase models.OutboundCanonicalReorgCase,
	auditID uuid.UUID,
	now time.Time,
) error {
	var orphanReversals []models.ProjectAssetPosting
	if err := tx.Raw(`
		SELECT posting.*
		  FROM outbound_canonical_reorg_posting_links link
		  JOIN project_asset_postings posting ON posting.id = link.posting_id
		 WHERE link.case_id = ?
		   AND link.role = 'orphan_reversal'
		 ORDER BY posting.project_asset_account_id, posting.id
		 FOR UPDATE OF posting
	`, reorgCase.ID).Scan(&orphanReversals).Error; err != nil {
		return fmt.Errorf("load outbound canonical orphan reversals: %w", err)
	}
	for _, orphanReversal := range orphanReversals {
		var childCount int64
		if err := tx.Model(&models.ProjectAssetPosting{}).
			Where("reverses_posting_id = ?", orphanReversal.ID).Count(&childCount).Error; err != nil {
			return fmt.Errorf("inspect outbound canonical orphan reversal: %w", err)
		}
		if childCount != 0 {
			return errors.New("outbound canonical orphan reversal was already re-debited")
		}
		redebit := models.ProjectAssetPosting{
			ID: uuid.New(), ProjectAssetAccountID: orphanReversal.ProjectAssetAccountID,
			ProjectID: orphanReversal.ProjectID, BlockchainID: orphanReversal.BlockchainID,
			ChainAssetID: orphanReversal.ChainAssetID,
			Direction:    models.ProjectAssetPostingDirectionDebit,
			Amount:       orphanReversal.Amount, RawAmount: orphanReversal.Amount.String(),
			Role: models.ProjectAssetPostingRoleReversal, SourceType: models.ProjectAssetPostingSourceReversal,
			AuditEventID: &auditID, ReversesPostingID: &orphanReversal.ID,
			CreatedBy: workerID, EffectiveAt: now, CreatedAt: now,
		}
		if err := tx.Omit(clause.Associations).Create(&redebit).Error; err != nil {
			return fmt.Errorf("insert outbound canonical reappearance re-debit: %w", err)
		}
		link := models.OutboundCanonicalReorgPostingLink{
			CaseID: reorgCase.ID, PostingID: redebit.ID,
			Role: models.OutboundCanonicalReorgPostingRoleReappearanceRedebit, CreatedAt: now,
		}
		if err := tx.Omit(clause.Associations).Create(&link).Error; err != nil {
			return fmt.Errorf("link outbound canonical reappearance re-debit: %w", err)
		}
	}
	return nil
}

func unfreezeResolvedOutboundCanonicalReorgAccounts(tx *gorm.DB, caseID uuid.UUID, now time.Time) error {
	var accounts []models.ProjectAssetAccount
	if err := tx.Raw(`
		SELECT account.*
		  FROM project_asset_accounts account
		 WHERE account.id IN (
		       SELECT fence.project_asset_account_id
		         FROM outbound_canonical_reorg_account_fences fence
		        WHERE fence.case_id = ?
		 )
		 ORDER BY account.id
		 FOR UPDATE OF account
	`, caseID).Scan(&accounts).Error; err != nil {
		return fmt.Errorf("lock resolved outbound canonical reorg accounts: %w", err)
	}
	for _, account := range accounts {
		var otherOwners int64
		if err := tx.Table("outbound_canonical_reorg_account_fences AS fence").
			Joins("JOIN outbound_canonical_reorg_cases AS reorg_case ON reorg_case.id = fence.case_id").
			Where("fence.project_asset_account_id = ? AND fence.case_id <> ? AND reorg_case.status <> 'resolved'", account.ID, caseID).
			Count(&otherOwners).Error; err != nil {
			return fmt.Errorf("inspect outbound canonical reorg account owners: %w", err)
		}
		if otherOwners != 0 {
			continue
		}
		if account.Status != models.ProjectAssetAccountStatusFrozen ||
			account.StatusReasonCode == nil || *account.StatusReasonCode != outboundCanonicalReorgAccountReason {
			return errors.New("resolved outbound canonical reorg account lost its owned freeze")
		}
		update := tx.Model(&models.ProjectAssetAccount{}).
			Where("id = ? AND status = 'frozen' AND status_reason_code = ? AND lock_version = ?",
				account.ID, outboundCanonicalReorgAccountReason, account.LockVersion).
			Updates(map[string]any{
				"status":             models.ProjectAssetAccountStatusActive,
				"status_reason_code": nil,
				"lock_version":       account.LockVersion + 1,
				"updated_at":         now,
			})
		if update.Error != nil {
			return fmt.Errorf("unfreeze resolved outbound canonical reorg account: %w", update.Error)
		}
		if update.RowsAffected != 1 {
			return errors.New("resolved outbound canonical reorg account changed concurrently")
		}
	}
	return nil
}

func appendOutboundCanonicalResolutionEvent(
	tx *gorm.DB,
	reorgCase models.OutboundCanonicalReorgCase,
	eventType string,
	blockHash string,
	now time.Time,
) error {
	amounts, err := withdrawalPrincipalAmounts(tx, reorgCase.WithdrawalID, reorgCase.ChainAssetID)
	if err != nil {
		return err
	}
	payload, _ := json.Marshal(map[string]any{
		"withdrawal_id":  reorgCase.WithdrawalID.String(),
		"network_id":     reorgCase.BlockchainID.String(),
		"transaction_id": reorgCase.ChainTransactionID.String(),
		"tx_hash":        reorgCase.TxHash, "status": string(reorgCase.FormerWithdrawalStatus),
		"last_settled_status": string(reorgCase.FormerWithdrawalStatus),
		"generation":          reorgCase.Generation, "inclusion_block_hash": blockHash,
		"amounts": amounts,
	})
	keyEvent := strings.TrimPrefix(eventType, "withdrawal.")
	record := models.OutboxEvent{
		ID: uuid.New(), ProjectID: &reorgCase.ProjectID,
		DeduplicationKey: "withdrawal:" + reorgCase.WithdrawalID.String() + ":" + keyEvent + ":" +
			fmt.Sprintf("%d", reorgCase.Generation) + ":" + blockHash,
		EventType: eventType, AggregateType: "withdrawal", AggregateID: reorgCase.WithdrawalID.String(),
		SchemaVersion: 1, Payload: datatypes.JSON(payload), OccurredAt: now, AvailableAt: now, CreatedAt: now,
	}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Omit(clause.Associations).Create(&record).Error; err != nil {
		return fmt.Errorf("append outbound canonical reorg resolution event: %w", err)
	}
	return nil
}
