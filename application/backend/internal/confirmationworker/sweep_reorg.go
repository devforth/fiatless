package confirmationworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	sweepCanonicalReorgReason        = "canonical_chain_reorg"
	sweepCanonicalReorgAccountReason = "evm_sweep_canonical_reorg"
)

// A sweep's principal and fee postings are chain-effect derived, so the generic
// reversal in ReverseReorgTx already unwinds them and materializeConfirmedEffects
// already re-applies them when the transaction returns. This file owns only the
// part with no other owner: the sweep state machine and the account fences that
// keep the swept balance unspendable while the transaction's fate is unknown.

type sweepCanonicalReorgCandidate struct {
	ExecutionID               uuid.UUID                    `gorm:"column:execution_id"`
	ProjectID                 uuid.UUID                    `gorm:"column:project_id"`
	BlockchainID              uuid.UUID                    `gorm:"column:blockchain_id"`
	ChainAssetID              uuid.UUID                    `gorm:"column:chain_asset_id"`
	FeeReservationID          uuid.UUID                    `gorm:"column:fee_reservation_id"`
	ChainTransactionID        uuid.UUID                    `gorm:"column:chain_transaction_id"`
	SignedTransactionIntentID uuid.UUID                    `gorm:"column:signed_transaction_intent_id"`
	TransactionLinkID         uuid.UUID                    `gorm:"column:transaction_link_id"`
	TxHash                    string                       `gorm:"column:tx_hash"`
	SourceAddress             string                       `gorm:"column:source_address"`
	DestinationAddress        string                       `gorm:"column:destination_address"`
	ExecutionStatus           string                       `gorm:"column:execution_status"`
	FormerTransactionState    models.ChainTransactionState `gorm:"column:former_transaction_state"`
	FormerInclusionBlockID    uuid.UUID                    `gorm:"column:former_inclusion_block_id"`
	FormerInclusionPosition   int64                        `gorm:"column:former_inclusion_position"`
	FormerInclusionBlockHash  string                       `gorm:"column:former_inclusion_block_hash"`
	NativeAssetID             uuid.UUID                    `gorm:"column:native_asset_id"`
}

// projectSweepCanonicalReorg opens the fail-closed overlay for a settled sweep
// leg whose transaction was just reverted. It runs inside the live scanner's own
// rewind transaction, so the leg stops being settled and the affected balances
// stop being spendable at the same instant the chain evidence changes.
func (p *Processor) projectSweepCanonicalReorg(
	ctx context.Context,
	tx *gorm.DB,
	transactionID uuid.UUID,
	now time.Time,
) error {
	candidate, found, err := loadSweepCanonicalReorgCandidate(ctx, tx, transactionID)
	if err != nil || !found {
		return err
	}

	var existing models.EVMSweepCanonicalReorgCase
	existingResult := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("evm_sweep_leg_execution_id = ? AND status <> ?",
			candidate.ExecutionID, models.EVMSweepCanonicalReorgStatusResolved).
		First(&existing)
	if existingResult.Error == nil {
		// Replaying the same rewind must be a no-op, but a *different* orphaned
		// transaction for the same leg means our evidence is inconsistent.
		if existing.ChainTransactionID != candidate.ChainTransactionID ||
			existing.TxHash != candidate.TxHash ||
			existing.FormerInclusionBlockHash != candidate.FormerInclusionBlockHash {
			return errors.New("EVM sweep canonical reorg case conflicts with current reverted evidence")
		}
		return nil
	}
	if !errors.Is(existingResult.Error, gorm.ErrRecordNotFound) {
		return fmt.Errorf("load active EVM sweep canonical reorg case: %w", existingResult.Error)
	}

	generation, err := nextSweepCanonicalReorgGeneration(tx, candidate.ExecutionID)
	if err != nil {
		return err
	}
	caseID := uuid.New()
	auditID, err := appendSweepCanonicalReorgAudit(tx, p.workerID, candidate, caseID, generation, now)
	if err != nil {
		return err
	}
	reorgCase := models.EVMSweepCanonicalReorgCase{
		ID: caseID, EVMSweepLegExecutionID: candidate.ExecutionID,
		ProjectID: candidate.ProjectID, BlockchainID: candidate.BlockchainID,
		ChainAssetID:              candidate.ChainAssetID,
		ChainTransactionID:        candidate.ChainTransactionID,
		SignedTransactionIntentID: candidate.SignedTransactionIntentID,
		TransactionLinkID:         candidate.TransactionLinkID,
		FeeReservationID:          candidate.FeeReservationID,
		Generation:                generation,
		Status:                    models.EVMSweepCanonicalReorgStatusOpen,
		TxHash:                    candidate.TxHash,
		SourceAddress:             candidate.SourceAddress,
		DestinationAddress:        candidate.DestinationAddress,
		FormerExecutionStatus:     candidate.ExecutionStatus,
		FormerTransactionState:    candidate.FormerTransactionState,
		FormerInclusionBlockID:    candidate.FormerInclusionBlockID,
		FormerInclusionPosition:   candidate.FormerInclusionPosition,
		FormerInclusionBlockHash:  candidate.FormerInclusionBlockHash,
		ReasonCode:                sweepCanonicalReorgReason, AuditEventID: &auditID,
		DetectedBy: p.workerID, DetectedAt: now, CreatedAt: now, UpdatedAt: now,
	}
	if err := tx.Omit(clause.Associations).Create(&reorgCase).Error; err != nil {
		return fmt.Errorf("insert EVM sweep canonical reorg case: %w", err)
	}
	if err := freezeSweepCanonicalReorgAccounts(tx, reorgCase, candidate, now); err != nil {
		return err
	}
	if err := markSweepExecutionReorgPending(tx, candidate.ExecutionID, now); err != nil {
		return err
	}
	return appendSweepCanonicalReorgEvent(
		tx, reorgCase, "sweep.reorg_detected", "reconciliation_required", now)
}

func loadSweepCanonicalReorgCandidate(
	ctx context.Context,
	tx *gorm.DB,
	transactionID uuid.UUID,
) (sweepCanonicalReorgCandidate, bool, error) {
	var candidate sweepCanonicalReorgCandidate
	result := tx.WithContext(ctx).Raw(`
		SELECT execution.id AS execution_id,
		       execution.project_id,
		       execution.blockchain_id,
		       execution.chain_asset_id,
		       execution.fee_reservation_id,
		       execution.status AS execution_status,
		       execution.source_address,
		       execution.destination_address,
		       link.id AS transaction_link_id,
		       link.signed_transaction_intent_id,
		       transaction.id AS chain_transaction_id,
		       transaction.tx_hash,
		       CASE
		         WHEN transaction.confirmed_at IS NOT NULL THEN 'confirmed'
		         ELSE 'detected'
		       END AS former_transaction_state,
		       inclusion.block_id AS former_inclusion_block_id,
		       inclusion.block_position AS former_inclusion_position,
		       inclusion.block_hash AS former_inclusion_block_hash,
		       native_asset.id AS native_asset_id
		  FROM chain_transactions transaction
		  JOIN evm_sweep_transaction_links link
		    ON link.chain_transaction_id = transaction.id
		   AND link.blockchain_id = transaction.blockchain_id
		  JOIN evm_sweep_leg_executions execution
		    ON execution.id = link.evm_sweep_leg_execution_id
		   AND execution.project_id = link.project_id
		   AND execution.blockchain_id = link.blockchain_id
		  JOIN LATERAL (
		       -- A network has exactly one native asset; the ordering makes the
		       -- read deterministic rather than trusting that invariant.
		       SELECT asset.id
		         FROM chain_assets asset
		        WHERE asset.blockchain_id = transaction.blockchain_id
		          AND asset.standard = 'native'
		        ORDER BY asset.id
		        LIMIT 1
		  ) native_asset ON TRUE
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
		   AND execution.status = 'settled'
		 FOR UPDATE OF execution
	`, transactionID).Scan(&candidate)
	if result.Error != nil {
		return sweepCanonicalReorgCandidate{}, false,
			fmt.Errorf("load reverted EVM sweep settlement: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return sweepCanonicalReorgCandidate{}, false, nil
	}
	// gorm's Scan into a struct silently keeps the first row and discards the
	// rest. One canonical transaction settles one execution today, so more than
	// one row means the join no longer describes reality — and handling only the
	// first would open a reorg case for one execution while its siblings stayed
	// 'settled' against a reverted transaction, with their accounts never
	// fenced. Fail closed instead of recovering part of the damage.
	if result.RowsAffected > 1 {
		return sweepCanonicalReorgCandidate{}, false, fmt.Errorf(
			"reverted transaction %s matched %d settled sweep executions, expected one",
			transactionID, result.RowsAffected)
	}
	if candidate.ExecutionID == uuid.Nil || candidate.ProjectID == uuid.Nil ||
		candidate.BlockchainID == uuid.Nil || candidate.ChainAssetID == uuid.Nil ||
		candidate.FeeReservationID == uuid.Nil || candidate.ChainTransactionID == uuid.Nil ||
		candidate.SignedTransactionIntentID == uuid.Nil || candidate.TransactionLinkID == uuid.Nil ||
		candidate.NativeAssetID == uuid.Nil || candidate.FormerInclusionBlockID == uuid.Nil ||
		candidate.FormerInclusionPosition < 0 ||
		strings.TrimSpace(candidate.FormerInclusionBlockHash) == "" ||
		strings.TrimSpace(candidate.TxHash) == "" {
		return sweepCanonicalReorgCandidate{}, false,
			errors.New("reverted EVM sweep settlement evidence is incomplete")
	}
	return candidate, true, nil
}

func nextSweepCanonicalReorgGeneration(tx *gorm.DB, executionID uuid.UUID) (int64, error) {
	var generation int64
	if err := tx.Raw(`
		SELECT coalesce(max(generation), 0) + 1
		  FROM evm_sweep_canonical_reorg_cases
		 WHERE evm_sweep_leg_execution_id = ?
	`, executionID).Scan(&generation).Error; err != nil {
		return 0, fmt.Errorf("compute EVM sweep canonical reorg generation: %w", err)
	}
	if generation <= 0 {
		return 0, errors.New("invalid EVM sweep canonical reorg generation")
	}
	return generation, nil
}

// freezeSweepCanonicalReorgAccounts fences the swept asset's account and, when
// the fee is paid in a different asset, the native account too. Freezing is what
// stops a withdrawal from spending a balance whose backing transaction has left
// the chain.
func freezeSweepCanonicalReorgAccounts(
	tx *gorm.DB,
	reorgCase models.EVMSweepCanonicalReorgCase,
	candidate sweepCanonicalReorgCandidate,
	now time.Time,
) error {
	type fenceTarget struct {
		assetID uuid.UUID
		purpose models.EVMSweepCanonicalReorgAccountPurpose
	}
	targets := []fenceTarget{{
		assetID: candidate.ChainAssetID,
		purpose: models.EVMSweepCanonicalReorgAccountPurposePrincipal,
	}}
	if candidate.NativeAssetID != candidate.ChainAssetID {
		targets = append(targets, fenceTarget{
			assetID: candidate.NativeAssetID,
			purpose: models.EVMSweepCanonicalReorgAccountPurposeNetworkFee,
		})
	}

	for _, target := range targets {
		var account models.ProjectAssetAccount
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("project_id = ? AND blockchain_id = ? AND chain_asset_id = ?",
				candidate.ProjectID, candidate.BlockchainID, target.assetID).
			First(&account).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// A settled sweep always posted through its account; a missing one
			// means the settlement evidence and the ledger disagree.
			return errors.New("EVM sweep canonical reorg cannot fence a missing project asset account")
		}
		if err != nil {
			return fmt.Errorf("lock EVM sweep canonical reorg account: %w", err)
		}

		switch account.Status {
		case models.ProjectAssetAccountStatusActive:
			result := tx.Model(&models.ProjectAssetAccount{}).
				Where("id = ? AND status = 'active' AND lock_version = ?",
					account.ID, account.LockVersion).
				Updates(map[string]any{
					"status":             models.ProjectAssetAccountStatusFrozen,
					"status_reason_code": sweepCanonicalReorgAccountReason,
					"lock_version":       account.LockVersion + 1,
					"updated_at":         now,
				})
			if result.Error != nil {
				return fmt.Errorf("freeze EVM sweep canonical reorg account: %w", result.Error)
			}
			if result.RowsAffected != 1 {
				return errors.New("EVM sweep canonical reorg account changed concurrently")
			}
		case models.ProjectAssetAccountStatusFrozen:
			if account.StatusReasonCode == nil ||
				*account.StatusReasonCode != sweepCanonicalReorgAccountReason {
				return errors.New("EVM sweep canonical reorg account is frozen by another safety owner")
			}
		default:
			return errors.New("EVM sweep canonical reorg cannot fence a closed account")
		}

		fence := models.EVMSweepCanonicalReorgAccountFence{
			CaseID: reorgCase.ID, ProjectAssetAccountID: account.ID,
			ProjectID: candidate.ProjectID, BlockchainID: candidate.BlockchainID,
			ChainAssetID: target.assetID, Purpose: target.purpose, CreatedAt: now,
		}
		if err := tx.Omit(clause.Associations).Create(&fence).Error; err != nil {
			return fmt.Errorf("insert EVM sweep canonical reorg account fence: %w", err)
		}
	}
	return nil
}

func markSweepExecutionReorgPending(tx *gorm.DB, executionID uuid.UUID, now time.Time) error {
	result := tx.Table("evm_sweep_leg_executions").
		Where("id = ? AND status = 'settled'", executionID).
		Updates(map[string]any{"status": "reorg_pending", "updated_at": now})
	if result.Error != nil {
		return fmt.Errorf("mark EVM sweep execution reorg pending: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return errors.New("EVM sweep execution left settled concurrently")
	}
	return nil
}

// resolveSweepCanonicalReorg closes a case when the exact same transaction
// becomes canonical again. Anything else about it that changed — a different
// outcome, a different sender — parks the case for a human instead.
func (p *Processor) resolveSweepCanonicalReorg(
	ctx context.Context,
	tx *gorm.DB,
	transaction *models.ChainTransaction,
	now time.Time,
) error {
	if transaction == nil || transaction.ID == uuid.Nil {
		return errors.New("confirmed EVM sweep reorg resolution lacks a transaction")
	}
	var reorgCase models.EVMSweepCanonicalReorgCase
	result := tx.WithContext(ctx).Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("chain_transaction_id = ? AND status IN ?", transaction.ID,
			[]models.EVMSweepCanonicalReorgStatus{
				models.EVMSweepCanonicalReorgStatusOpen,
				models.EVMSweepCanonicalReorgStatusReappeared,
			}).
		Order("generation DESC").First(&reorgCase)
	if errors.Is(result.Error, gorm.ErrRecordNotFound) {
		return nil
	}
	if result.Error != nil {
		return fmt.Errorf("load EVM sweep canonical reorg resolution case: %w", result.Error)
	}

	// The reappearing transaction must be the same transaction in every respect
	// that mattered when it settled. A divergence here is exactly the case the
	// operator has to look at; it must never be resolved automatically.
	if attention := sweepReappearanceDivergence(reorgCase, transaction); attention != "" {
		return p.parkSweepCanonicalReorg(tx, reorgCase, attention, now)
	}

	if reorgCase.Status == models.EVMSweepCanonicalReorgStatusOpen {
		update := tx.Model(&models.EVMSweepCanonicalReorgCase{}).
			Where("id = ? AND status = 'open'", reorgCase.ID).
			Updates(map[string]any{
				"status":        models.EVMSweepCanonicalReorgStatusReappeared,
				"reappeared_at": now, "updated_at": now,
			})
		if update.Error != nil {
			return fmt.Errorf("mark EVM sweep transaction reappeared: %w", update.Error)
		}
		if update.RowsAffected != 1 {
			return errors.New("EVM sweep canonical reorg case changed concurrently")
		}
		reorgCase.Status = models.EVMSweepCanonicalReorgStatusReappeared
		reorgCase.ReappearedAt = &now
	}

	// Re-settle the leg before resolving the case: the leg guard requires a
	// 'reappeared' case, and the deferred fence barrier requires the case to be
	// resolved only once nothing depends on the fences.
	if err := resettleSweepExecution(tx, reorgCase.EVMSweepLegExecutionID, now); err != nil {
		return err
	}
	update := tx.Model(&models.EVMSweepCanonicalReorgCase{}).
		Where("id = ? AND status = 'reappeared'", reorgCase.ID).
		Updates(map[string]any{
			"status":      models.EVMSweepCanonicalReorgStatusResolved,
			"resolved_at": now, "updated_at": now,
		})
	if update.Error != nil {
		return fmt.Errorf("resolve EVM sweep canonical reorg case: %w", update.Error)
	}
	if update.RowsAffected != 1 {
		return errors.New("EVM sweep canonical reorg resolution changed concurrently")
	}
	if err := unfreezeResolvedSweepReorgAccounts(tx, reorgCase.ID, now); err != nil {
		return err
	}
	reorgCase.Status = models.EVMSweepCanonicalReorgStatusResolved
	reorgCase.ResolvedAt = &now
	return appendSweepCanonicalReorgEvent(tx, reorgCase, "sweep.reorg_resolved", "settled", now)
}

// sweepReappearanceDivergence returns a safe reason code when the reappeared
// transaction is not the one that settled, or "" when it is.
func sweepReappearanceDivergence(
	reorgCase models.EVMSweepCanonicalReorgCase,
	transaction *models.ChainTransaction,
) string {
	if transaction.TxHash != reorgCase.TxHash {
		return "reappeared_hash_mismatch"
	}
	if transaction.Succeeded == nil {
		return "reappeared_outcome_unknown"
	}
	if !*transaction.Succeeded {
		// The sweep settled on a successful transfer; a failed reappearance
		// means the swept value never moved.
		return "reappeared_transaction_failed"
	}
	if transaction.SenderAddress == nil ||
		!sameChainAddress(*transaction.SenderAddress, reorgCase.SourceAddress) {
		return "reappeared_sender_mismatch"
	}
	return ""
}

// evmAddressShape is the only address form in this deployment that compares
// case-insensitively. Nothing else can wear it: base58check starts 'T' or a
// base58 digit, bech32 carries its human-readable prefix, and none of them is
// 0x-prefixed 20-byte hex.
var evmAddressShape = regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`)

// sameChainAddress is address equality for two canonically stored addresses.
//
// It replaced strings.EqualFold, which is the right equality for EVM and the
// wrong one for every other chain this lane carries. Folding is SYMMETRIC, so it
// always matches — that is exactly what makes it dangerous here: on Tron two
// base58check addresses differing only in case are two DIFFERENT addresses, and
// folding them together makes a custody gate report a match on a mismatch. The
// gate this feeds decides whether a reappeared transaction may re-settle money
// automatically, so a false match spends against the wrong sender.
//
// The EVM fold is kept rather than dropped, gated on the shape above. Canonical
// ingestion stores an EVM address lowercased, so exact comparison would be
// enough today; keeping the fold means a checksummed spelling that reaches one
// side parks nothing for an operator, while a Tron address still compares byte
// for byte.
//
// It is duplicated from evmsweep.ProtocolProfile.sameAddress rather than shared:
// evmsweep depends on evmoutbound, whose tests depend on this package, so an
// import in that direction is a cycle. If a third home for chain families ever
// exists, both belong there.
func sameChainAddress(left, right string) bool {
	left, right = strings.TrimSpace(left), strings.TrimSpace(right)
	if evmAddressShape.MatchString(left) && evmAddressShape.MatchString(right) {
		return strings.EqualFold(left, right)
	}
	return left == right
}

// parkSweepCanonicalReorg is deliberately absorbing: it leaves every account
// frozen and the leg in operator_attention, so no automated path can spend or
// re-settle value whose chain history is in dispute.
func (p *Processor) parkSweepCanonicalReorg(
	tx *gorm.DB,
	reorgCase models.EVMSweepCanonicalReorgCase,
	reasonCode string,
	now time.Time,
) error {
	update := tx.Model(&models.EVMSweepCanonicalReorgCase{}).
		Where("id = ? AND status IN ('open','reappeared')", reorgCase.ID).
		Updates(map[string]any{
			"status":                models.EVMSweepCanonicalReorgStatusOperatorAttention,
			"operator_attention_at": now,
			"attention_reason_code": reasonCode,
			"updated_at":            now,
		})
	if update.Error != nil {
		return fmt.Errorf("park EVM sweep canonical reorg case: %w", update.Error)
	}
	if update.RowsAffected != 1 {
		return errors.New("EVM sweep canonical reorg case changed concurrently")
	}
	execution := tx.Table("evm_sweep_leg_executions").
		Where("id = ? AND status = 'reorg_pending'", reorgCase.EVMSweepLegExecutionID).
		Updates(map[string]any{
			"status":                 "operator_attention",
			"attention_reason_code":  reasonCode,
			"attention_requested_at": now,
			"updated_at":             now,
		})
	if execution.Error != nil {
		return fmt.Errorf("park EVM sweep execution: %w", execution.Error)
	}
	if execution.RowsAffected != 1 {
		return errors.New("EVM sweep execution left reorg_pending concurrently")
	}
	reorgCase.Status = models.EVMSweepCanonicalReorgStatusOperatorAttention
	reorgCase.OperatorAttentionAt = &now
	reorgCase.AttentionReasonCode = &reasonCode
	return appendSweepCanonicalReorgEvent(
		tx, reorgCase, "sweep.reorg_operator_attention", "operator_attention", now)
}

func resettleSweepExecution(tx *gorm.DB, executionID uuid.UUID, now time.Time) error {
	result := tx.Table("evm_sweep_leg_executions").
		Where("id = ? AND status = 'reorg_pending'", executionID).
		Updates(map[string]any{"status": "settled", "updated_at": now})
	if result.Error != nil {
		return fmt.Errorf("re-settle EVM sweep execution: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return errors.New("EVM sweep execution left reorg_pending concurrently")
	}
	return nil
}

// unfreezeResolvedSweepReorgAccounts thaws only accounts no other unresolved
// case still owns, so two overlapping reorgs cannot unfence each other's money.
func unfreezeResolvedSweepReorgAccounts(tx *gorm.DB, caseID uuid.UUID, now time.Time) error {
	var accounts []models.ProjectAssetAccount
	if err := tx.Raw(`
		SELECT account.*
		  FROM project_asset_accounts account
		 WHERE account.id IN (
		       SELECT fence.project_asset_account_id
		         FROM evm_sweep_canonical_reorg_account_fences fence
		        WHERE fence.case_id = ?
		 )
		 ORDER BY account.id
		 FOR UPDATE OF account
	`, caseID).Scan(&accounts).Error; err != nil {
		return fmt.Errorf("lock resolved EVM sweep reorg accounts: %w", err)
	}
	for _, account := range accounts {
		var otherOwners int64
		if err := tx.Table("evm_sweep_canonical_reorg_account_fences AS fence").
			Joins("JOIN evm_sweep_canonical_reorg_cases AS reorg_case ON reorg_case.id = fence.case_id").
			Where("fence.project_asset_account_id = ? AND fence.case_id <> ? AND reorg_case.status <> 'resolved'",
				account.ID, caseID).
			Count(&otherOwners).Error; err != nil {
			return fmt.Errorf("inspect EVM sweep reorg account ownership: %w", err)
		}
		if otherOwners > 0 {
			continue
		}
		// An outbound withdrawal reorg may hold the same account. Its own
		// resolution thaws it; this one must not.
		var outboundOwners int64
		if err := tx.Table("outbound_canonical_reorg_account_fences AS fence").
			Joins("JOIN outbound_canonical_reorg_cases AS reorg_case ON reorg_case.id = fence.case_id").
			Where("fence.project_asset_account_id = ? AND reorg_case.status <> 'resolved'", account.ID).
			Count(&outboundOwners).Error; err != nil {
			return fmt.Errorf("inspect outbound reorg account ownership: %w", err)
		}
		if outboundOwners > 0 {
			continue
		}
		if account.Status != models.ProjectAssetAccountStatusFrozen ||
			account.StatusReasonCode == nil ||
			*account.StatusReasonCode != sweepCanonicalReorgAccountReason {
			continue
		}
		result := tx.Model(&models.ProjectAssetAccount{}).
			Where("id = ? AND status = 'frozen' AND lock_version = ?", account.ID, account.LockVersion).
			Updates(map[string]any{
				"status":             models.ProjectAssetAccountStatusActive,
				"status_reason_code": nil,
				"lock_version":       account.LockVersion + 1,
				"updated_at":         now,
			})
		if result.Error != nil {
			return fmt.Errorf("thaw resolved EVM sweep reorg account: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return errors.New("resolved EVM sweep reorg account changed concurrently")
		}
	}
	return nil
}

func appendSweepCanonicalReorgAudit(
	tx *gorm.DB,
	workerID string,
	candidate sweepCanonicalReorgCandidate,
	caseID uuid.UUID,
	generation int64,
	now time.Time,
) (uuid.UUID, error) {
	auditID := uuid.New()
	metadata, _ := json.Marshal(map[string]any{
		"case_id": caseID.String(), "generation": generation,
		"chain_transaction_id":        candidate.ChainTransactionID.String(),
		"tx_hash":                     candidate.TxHash,
		"former_inclusion_block_hash": candidate.FormerInclusionBlockHash,
		"former_inclusion_position":   candidate.FormerInclusionPosition,
	})
	audit := models.AuditEvent{
		ID: auditID, ProjectID: &candidate.ProjectID, ActorType: models.AuditActorTypeWorker,
		ActorID: workerID, Action: "sweep.canonical_reorg_detected",
		TargetType: "evm_sweep_leg_execution", TargetID: candidate.ExecutionID.String(),
		Metadata: datatypes.JSON(metadata), OccurredAt: now, CreatedAt: now,
	}
	if err := tx.Omit(clause.Associations).Create(&audit).Error; err != nil {
		return uuid.Nil, fmt.Errorf("append EVM sweep canonical reorg audit: %w", err)
	}
	return auditID, nil
}

func appendSweepCanonicalReorgEvent(
	tx *gorm.DB,
	reorgCase models.EVMSweepCanonicalReorgCase,
	eventType string,
	effectiveStatus string,
	now time.Time,
) error {
	payload, err := json.Marshal(map[string]any{
		"case_id":                reorgCase.ID.String(),
		"execution_id":           reorgCase.EVMSweepLegExecutionID.String(),
		"generation":             reorgCase.Generation,
		"status":                 effectiveStatus,
		"tx_hash":                reorgCase.TxHash,
		"chain_transaction_id":   reorgCase.ChainTransactionID.String(),
		"reason_code":            reorgCase.ReasonCode,
		"attention_reason_code":  reorgCase.AttentionReasonCode,
		"former_inclusion_block": reorgCase.FormerInclusionBlockHash,
	})
	if err != nil {
		return fmt.Errorf("encode EVM sweep canonical reorg event: %w", err)
	}
	projectID := reorgCase.ProjectID
	event := models.OutboxEvent{
		ID: uuid.New(), ProjectID: &projectID,
		DeduplicationKey: fmt.Sprintf("sweep-reorg:%s:%s", reorgCase.ID, eventType),
		EventType:        eventType, AggregateType: "evm_sweep_leg_execution",
		AggregateID: reorgCase.EVMSweepLegExecutionID.String(), SchemaVersion: 1,
		Payload: datatypes.JSON(payload), OccurredAt: now, AvailableAt: now, CreatedAt: now,
	}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).
		Omit(clause.Associations).Create(&event).Error; err != nil {
		return fmt.Errorf("append EVM sweep canonical reorg event: %w", err)
	}
	return nil
}
