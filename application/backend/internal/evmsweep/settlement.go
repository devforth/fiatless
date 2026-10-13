package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/outbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	ErrNoSweepSettlement       = errors.New("no EVM sweep settlement work")
	ErrSweepSettlementConflict = errors.New(
		"EVM sweep settlement conflicts with persisted evidence",
	)
	ErrSweepFeeExceedsHold = errors.New(
		"confirmed EVM sweep network fee exceeds its reserved maximum",
	)
)

// Safe to log: durable identities only.
type SweepSettlementResult struct {
	ExecutionID        uuid.UUID
	ChainTransactionID uuid.UUID
	Linked             bool
	// Fee charged and hold answered for; says nothing about delivery (see Failed).
	Settled     bool
	ItemSettled bool
	// Executed but refused on chain: fee charged, nothing swept, leg parked.
	Failed bool
}

// Posts nothing (ingestion posts principal and fee); it only charges the hold against the fee posting.
func (s *ExecutionStore) SettleNextCanonicalSweep(
	ctx context.Context,
	workerID string,
	networkIDs []uuid.UUID,
) (SweepSettlementResult, error) {
	workerID = strings.TrimSpace(workerID)
	allowed, err := normalizeExecutionNetworks(networkIDs)
	if s == nil || s.db == nil || ctx == nil || err != nil ||
		!validSweepBroadcastActor(workerID) {
		return SweepSettlementResult{}, ErrSweepSettlementConflict
	}

	var (
		result  SweepSettlementResult
		refused error
	)
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		candidate, found, err := findSweepSettlementCandidate(tx, allowed)
		if err != nil {
			return err
		}
		if !found {
			return ErrNoSweepSettlement
		}
		var settleErr error
		refusal := outbound.Savepoint(tx, func(tx *gorm.DB) error {
			if candidate.TransactionState == "confirmed" {
				current, err := lockSweepSettlementTransaction(tx, candidate)
				if err != nil || !current {
					return err
				}
			}
			// Resolve the full locator before taking the shared money-path locks.
			locator, err := locateSweepBroadcast(tx, sweepSettlementLocator(candidate))
			if err != nil {
				return err
			}
			state, err := lockSweepBroadcastState(tx, s, locator, persistedEvidence)
			if err != nil {
				return err
			}
			if !validSweepSettlementState(state, candidate) {
				return ErrSweepSettlementConflict
			}
			now, err := sweepBroadcastDatabaseTime(tx)
			if err != nil {
				return err
			}
			result = SweepSettlementResult{
				ExecutionID:        candidate.ExecutionID,
				ChainTransactionID: candidate.TransactionID,
			}

			// Visibility first: ingestion posts effects only for a project that already owns the transaction.
			if err := ensureSweepTransactionRole(tx, candidate, now); err != nil {
				return err
			}
			linked, err := ensureSweepTransactionLink(tx, state, candidate, workerID, now)
			if err != nil {
				return err
			}
			result.Linked = linked

			// Linking after confirmation is safe: the confirmation worker re-claims an unposted effect.
			if candidate.TransactionState != "confirmed" {
				return nil
			}
			// Its own savepoint: a refused fee keeps the link, which owns the treasury's credit.
			settleErr = outbound.Savepoint(tx, func(tx *gorm.DB) error {
				return settleConfirmedSweepLeg(tx, state, candidate, workerID, now, &result)
			})
			return nil
		})
		if refusal == nil {
			refusal = settleErr
		}
		if refusal == nil {
			return nil
		}
		refused = fmt.Errorf("%w: sweep leg %s: %w", outbound.ErrSettlementRefused,
			candidate.ExecutionID, normalizeSweepSettlementError(refusal))
		return recordSweepSettlementRefusal(tx, candidate.ExecutionID)
	})
	if err != nil {
		if errors.Is(err, ErrNoSweepSettlement) {
			return SweepSettlementResult{}, ErrNoSweepSettlement
		}
		return SweepSettlementResult{}, normalizeSweepSettlementError(err)
	}
	if refused != nil {
		return SweepSettlementResult{}, refused
	}
	return result, nil
}

func settleConfirmedSweepLeg(
	tx *gorm.DB,
	state sweepBroadcastState,
	candidate sweepSettlementCandidate,
	workerID string,
	now time.Time,
	result *SweepSettlementResult,
) error {
	if !candidate.TransactionHasOutcome ||
		candidate.TransactionConfirmedAt == nil ||
		strings.TrimSpace(candidate.TransactionFee) == "" ||
		!sweepSettlementSenderMatches(
			state.Intent.Protocol,
			candidate.TransactionSender,
			state.Execution.SourceAddress,
			// The fee payer on Solana, where the treasury pays and receives; ignored elsewhere.
			state.Execution.DestinationAddress,
		) {
		return ErrSweepSettlementConflict
	}

	posting, err := lockSweepFeePosting(tx, state, candidate)
	if err != nil {
		return err
	}
	if posting.ID == uuid.Nil {
		fee, feeErr := ledger.ParseExactAmount(candidate.TransactionFee)
		if feeErr != nil {
			return ErrSweepSettlementConflict
		}
		if !fee.IsZero() {
			// Ingestion has not written the fee posting yet; the next pass settles.
			return nil
		}
		// A free leg has no fee effect to post: waiting would be forever, so settle a zero charge.
		posting = sweepFeePosting{Amount: "0"}
	}
	// Charge the fee before the leg leaves broadcast; close the hold only after the last leg.
	if err := recordSweepFeeSettlement(
		tx, state, posting, candidate.TransactionID, workerID, now); err != nil {
		return err
	}
	if err := confirmSweepNonceAllocation(tx, state, now); err != nil {
		return err
	}
	// A reverted leg must park, not settle, or a token leg the top-up never funded would be released.
	// The claim stays wide: filtering on succeeded = TRUE would strand every failed leg with its hold.
	if candidate.TransactionSucceeded {
		if err := markSweepExecutionSettled(tx, state, now); err != nil {
			return err
		}
	} else {
		if err := parkFailedSweepExecution(tx, state, now); err != nil {
			return err
		}
		result.Failed = true
	}
	consumed, err := consumeSweepFeeHold(tx, state, now)
	if err != nil {
		return err
	}
	if consumed {
		if err := markSweepItemSettled(tx, state, now); err != nil {
			return err
		}
		result.ItemSettled = true
	} else if result.Failed && state.Execution.Kind == "gas_top_up" {
		// Its token leg can never be created, so nothing will ever spend the rest of the hold.
		if err := endFailedTopUpPlan(tx, state, workerID, now); err != nil {
			return err
		}
	}
	result.Settled = true
	return nil
}

// findSweepSettlementCandidate orders by this, so a leg that cannot settle never comes first again.
func recordSweepSettlementRefusal(tx *gorm.DB, executionID uuid.UUID) error {
	result := tx.Exec(`
		UPDATE evm_sweep_leg_executions
		   SET metadata = metadata || jsonb_build_object('settlement_refused_at', clock_timestamp()),
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'broadcast'
	`, executionID)
	if result.Error != nil {
		return fmt.Errorf("record the refused EVM sweep settlement: %w", result.Error)
	}
	return nil
}

// Family equality (never EqualFold off EVM); on Solana the canonical sender is the fee payer.
func sweepSettlementSenderMatches(protocol, sender, source, feePayer string) bool {
	profile, err := sweepIntentProfile(protocol)
	if err != nil {
		return false
	}
	expected := source
	if profile.FeePayerIsSeparate {
		expected = feePayer
	}
	if strings.TrimSpace(expected) == "" {
		return false
	}
	return profile.sameAddress(strings.TrimSpace(sender), expected)
}

// The intent column spells EVM 'evm', not the CAIP-2 'eip155' profileFor expects.
func sweepIntentProfile(protocol string) (ProtocolProfile, error) {
	if protocol == "evm" {
		return EIP155Profile, nil
	}
	return profileFor(protocol)
}

type sweepSettlementCandidate struct {
	ExecutionID            uuid.UUID  `gorm:"column:execution_id"`
	ItemID                 uuid.UUID  `gorm:"column:item_id"`
	SessionID              uuid.UUID  `gorm:"column:session_id"`
	BlockchainID           uuid.UUID  `gorm:"column:blockchain_id"`
	ChainAssetID           uuid.UUID  `gorm:"column:chain_asset_id"`
	NonceStateID           uuid.UUID  `gorm:"column:nonce_state_id"`
	AllocationID           uuid.UUID  `gorm:"column:allocation_id"`
	IntentID               uuid.UUID  `gorm:"column:intent_id"`
	AttemptID              uuid.UUID  `gorm:"column:attempt_id"`
	AttemptToken           uuid.UUID  `gorm:"column:attempt_token"`
	TxHash                 string     `gorm:"column:tx_hash"`
	TransactionID          uuid.UUID  `gorm:"column:transaction_id"`
	TransactionState       string     `gorm:"column:transaction_state"`
	TransactionHasOutcome  bool       `gorm:"column:transaction_has_outcome"`
	TransactionSucceeded   bool       `gorm:"column:transaction_succeeded"`
	TransactionFee         string     `gorm:"column:transaction_fee"`
	TransactionSender      string     `gorm:"column:transaction_sender"`
	TransactionConfirmedAt *time.Time `gorm:"column:transaction_confirmed_at"`
	TransactionInclusion   *uuid.UUID `gorm:"column:transaction_inclusion_block_id"`
}

// The scanner fences, then locks, this checkpoint for a rewind, both FOR UPDATE: under this lock none is pending or
// can start.
func lockSweepSettlementTransaction(tx *gorm.DB, candidate sweepSettlementCandidate) (bool, error) {
	profile, _, err := readNetworkProfile(tx, candidate.BlockchainID)
	if err != nil {
		return false, err
	}
	var checkpoints []struct {
		Stale bool `gorm:"column:scanner_stale"`
	}
	if err := tx.Raw(`
		SELECT scanner_stale
		  FROM chain_sync_checkpoints
		 WHERE blockchain_id = ? AND stream = ?
		 FOR KEY SHARE
	`, candidate.BlockchainID, profile.CheckpointStream).Scan(&checkpoints).Error; err != nil {
		return false, fmt.Errorf("lock the EVM sweep settlement's checkpoint: %w", err)
	}
	if len(checkpoints) != 1 || checkpoints[0].Stale {
		return false, nil
	}
	var current struct {
		State     string     `gorm:"column:state"`
		Inclusion *uuid.UUID `gorm:"column:inclusion_block_id"`
	}
	if err := tx.Raw(`
		SELECT state, inclusion_block_id
		  FROM chain_transactions
		 WHERE id = ? AND blockchain_id = ?
		 FOR SHARE
	`, candidate.TransactionID, candidate.BlockchainID).Scan(&current).Error; err != nil {
		return false, fmt.Errorf("lock the EVM sweep settlement's transaction: %w", err)
	}
	return current.State == "confirmed" && current.Inclusion != nil &&
		candidate.TransactionInclusion != nil && *current.Inclusion == *candidate.TransactionInclusion, nil
}

func findSweepSettlementCandidate(
	tx *gorm.DB,
	networkIDs []uuid.UUID,
) (sweepSettlementCandidate, bool, error) {
	var candidate sweepSettlementCandidate
	result := tx.Raw(`
		SELECT execution.id AS execution_id,
		       execution.evm_sweep_item_id AS item_id,
		       execution.session_id,
		       execution.blockchain_id, execution.chain_asset_id,
		       allocation.nonce_state_id,
		       allocation.id AS allocation_id,
		       intent.id AS intent_id,
		       intent.tx_hash,
		       root_attempt.id AS attempt_id,
		       root_attempt.attempt_token,
		       transaction.id AS transaction_id,
		       transaction.state AS transaction_state,
		       transaction.succeeded IS NOT NULL AS transaction_has_outcome,
		       COALESCE(transaction.succeeded, FALSE) AS transaction_succeeded,
		       COALESCE(transaction.fee::text, '') AS transaction_fee,
		       COALESCE(transaction.sender_address, '') AS transaction_sender,
		       transaction.confirmed_at AS transaction_confirmed_at,
		       transaction.inclusion_block_id AS transaction_inclusion_block_id
		  FROM evm_sweep_leg_executions AS execution
		  JOIN evm_sweep_signed_transaction_intents AS intent
		    ON intent.evm_sweep_leg_execution_id = execution.id
		   AND intent.blockchain_id = execution.blockchain_id
		  JOIN evm_sweep_nonce_allocations AS allocation
		    ON allocation.id = intent.evm_sweep_nonce_allocation_id
		   AND allocation.evm_sweep_leg_execution_id = execution.id
		   AND allocation.blockchain_id = execution.blockchain_id
		  JOIN evm_sweep_broadcast_attempts AS root_attempt
		    ON root_attempt.signed_transaction_intent_id = intent.id
		   AND root_attempt.reconciliation_case_id IS NULL
		  JOIN chain_transactions AS transaction
		    ON transaction.blockchain_id = execution.blockchain_id
		   AND transaction.tx_hash = intent.tx_hash
		 WHERE execution.blockchain_id IN ?
		   AND execution.status = 'broadcast'
		   AND allocation.status = 'broadcast'
		   AND transaction.state IN ('detected','confirming','confirmed')
		   -- The fence the locked phase checks: a network whose scanner is stale never heads every network's queue.
		   AND EXISTS (
		       SELECT 1
		         FROM chain_sync_checkpoints AS checkpoint
		         JOIN chain_runtime_identities AS stream_runtime
		           ON stream_runtime.blockchain_id = execution.blockchain_id
		         `+familyStreamJoinSQL("stream_family", "stream_runtime")+`
		        WHERE checkpoint.blockchain_id = execution.blockchain_id
		          AND checkpoint.stream = stream_family.checkpoint_stream
		          AND checkpoint.scanner_stale IS FALSE
		   )
		 ORDER BY (execution.metadata ->> 'settlement_refused_at')::timestamptz NULLS FIRST,
		       CASE WHEN transaction.state = 'confirmed' THEN 0 ELSE 1 END,
		       execution.created_at, execution.id
		 LIMIT 1
	`, networkIDs).Scan(&candidate)
	if result.Error != nil {
		return sweepSettlementCandidate{}, false,
			fmt.Errorf("find EVM sweep settlement candidate: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return sweepSettlementCandidate{}, false, nil
	}
	if candidate.ExecutionID == uuid.Nil || candidate.TransactionID == uuid.Nil {
		return sweepSettlementCandidate{}, false, ErrSweepSettlementConflict
	}
	return candidate, true, nil
}

func sweepSettlementLocator(
	candidate sweepSettlementCandidate,
) sweepBroadcastLocator {
	return sweepBroadcastLocator{
		ExecutionID:  candidate.ExecutionID,
		ItemID:       candidate.ItemID,
		SessionID:    candidate.SessionID,
		BlockchainID: candidate.BlockchainID,
		ChainAssetID: candidate.ChainAssetID,
		NonceStateID: candidate.NonceStateID,
		AllocationID: candidate.AllocationID,
		IntentID:     candidate.IntentID,
		AttemptID:    candidate.AttemptID,
		AttemptToken: candidate.AttemptToken,
	}
}

func validSweepSettlementState(
	state sweepBroadcastState,
	candidate sweepSettlementCandidate,
) bool {
	return state.structuralIdentityValid() &&
		verifySweepBroadcastEvidence(state) == nil &&
		state.Execution.Status == "broadcast" &&
		state.Allocation.Status == "broadcast" &&
		state.Allocation.TerminalAt == nil &&
		state.Intent.ID == candidate.IntentID &&
		state.Intent.TxHash == candidate.TxHash
}

func ensureSweepTransactionRole(
	tx *gorm.DB,
	candidate sweepSettlementCandidate,
	now time.Time,
) error {
	if err := tx.Exec(`
		INSERT INTO project_chain_transaction_roles (
			chain_transaction_id, blockchain_id, role, created_at
		) VALUES (?, ?, 'sweep', ?)
		ON CONFLICT DO NOTHING
	`, candidate.TransactionID,
		candidate.BlockchainID, now).Error; err != nil {
		return fmt.Errorf("grant EVM sweep transaction visibility: %w", err)
	}
	var present int64
	if err := tx.Raw(`
		SELECT count(*) FROM project_chain_transaction_roles
		 WHERE chain_transaction_id = ? AND role = 'sweep'
	`, candidate.TransactionID).Scan(&present).Error; err != nil {
		return fmt.Errorf("verify EVM sweep transaction visibility: %w", err)
	}
	if present != 1 {
		return ErrSweepSettlementConflict
	}
	return nil
}

// Ingestion reads this link to admit the treasury side, which owns no deposit wallet and would never post.
func ensureSweepTransactionLink(
	tx *gorm.DB,
	state sweepBroadcastState,
	candidate sweepSettlementCandidate,
	workerID string,
	now time.Time,
) (bool, error) {
	var existing struct {
		TransactionID uuid.UUID `gorm:"column:chain_transaction_id"`
	}
	result := tx.Raw(`
		SELECT chain_transaction_id
		  FROM evm_sweep_transaction_links
		 WHERE evm_sweep_leg_execution_id = ?
	`, candidate.ExecutionID).Scan(&existing)
	if result.Error != nil {
		return false, fmt.Errorf("load EVM sweep settlement link: %w", result.Error)
	}
	if result.RowsAffected == 1 {
		if existing.TransactionID != candidate.TransactionID {
			return false, ErrSweepSettlementConflict
		}
		return false, nil
	}
	if err := tx.Exec(`
		INSERT INTO evm_sweep_transaction_links (
			id, evm_sweep_leg_execution_id, signed_transaction_intent_id,
			chain_transaction_id, blockchain_id, tx_hash,
			source_address, destination_address, linked_by, linked_at, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, uuid.New(), candidate.ExecutionID, candidate.IntentID,
		candidate.TransactionID, candidate.BlockchainID,
		candidate.TxHash, state.Execution.SourceAddress,
		state.Execution.DestinationAddress, workerID, now, now).Error; err != nil {
		return false, fmt.Errorf("link EVM sweep settlement transaction: %w", err)
	}
	return true, nil
}

type sweepFeePosting struct {
	ID     uuid.UUID `gorm:"column:id"`
	Amount string    `gorm:"column:amount"`
}

func lockSweepFeePosting(
	tx *gorm.DB,
	state sweepBroadcastState,
	candidate sweepSettlementCandidate,
) (sweepFeePosting, error) {
	var posting sweepFeePosting
	result := tx.Raw(`
		SELECT posting.id, posting.amount::text AS amount
		  FROM project_asset_postings AS posting
		  JOIN chain_effects AS effect ON effect.id = posting.chain_effect_id
		  JOIN chain_events AS event
		    ON event.id = effect.event_id
		   AND event.blockchain_id = effect.blockchain_id
		 WHERE event.chain_transaction_id = ?
		   AND posting.project_asset_account_id = ?
		   AND posting.role = 'network_fee'
		   AND posting.direction = 'debit'
		 ORDER BY posting.created_at, posting.id
		 LIMIT 1
		 FOR UPDATE OF posting
	`, candidate.TransactionID,
		state.Evidence.feeReservation.ProjectAssetAccountID).Scan(&posting)
	if result.Error != nil {
		return sweepFeePosting{}, fmt.Errorf("lock EVM sweep fee posting: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return sweepFeePosting{}, nil
	}
	return posting, nil
}

func recordSweepFeeSettlement(
	tx *gorm.DB,
	state sweepBroadcastState,
	posting sweepFeePosting,
	transactionID uuid.UUID,
	workerID string,
	now time.Time,
) error {
	// What the hold still covers once its other legs are charged; the incident names anything past it.
	var remaining string
	if err := tx.Raw(`
		SELECT GREATEST(reservation.amount - COALESCE((
		    SELECT sum(settlement.amount)
		      FROM evm_sweep_fee_settlements AS settlement
		     WHERE settlement.fee_reservation_id = reservation.id
		       AND settlement.evm_sweep_leg_execution_id <> ?), 0), 0)::text
		  FROM evm_sweep_fee_reservations AS reservation
		 WHERE reservation.id = ?
	`, state.Execution.ExecutionID, state.Evidence.feeReservation.ID).Row().Scan(&remaining); err != nil {
		return fmt.Errorf("read what the EVM sweep fee hold still covers: %w", err)
	}
	if err := outbound.RaiseFeeHoldOverrun(
		tx, transactionID, state.Evidence.feeReservation.NativeChainAssetID, remaining, posting.Amount,
	); err != nil {
		return err
	}
	result := tx.Exec(`
		INSERT INTO evm_sweep_fee_settlements (
			id, fee_reservation_id, evm_sweep_leg_execution_id,
			project_asset_posting_id, blockchain_id, amount,
			settled_by, settled_at, created_at
		) VALUES (?, ?, ?, ?, ?, ?::numeric, ?, ?, ?)
		ON CONFLICT (evm_sweep_leg_execution_id) DO NOTHING
	`, uuid.New(), state.Evidence.feeReservation.ID, state.Execution.ExecutionID,
		nullableUUID(posting.ID), state.Session.BlockchainID,
		posting.Amount, workerID, now, now)
	if result.Error != nil {
		if isSweepFeeCeilingViolation(result.Error) {
			return ErrSweepFeeExceedsHold
		}
		return fmt.Errorf("record EVM sweep fee settlement: %w", result.Error)
	}
	return nil
}

func nullableUUID(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil {
		return nil
	}
	return &id
}

// Consuming early would release money a remaining leg still spends; only the consuming pass settles the item.
func consumeSweepFeeHold(
	tx *gorm.DB,
	state sweepBroadcastState,
	now time.Time,
) (bool, error) {
	var counts struct {
		Settled  int64 `gorm:"column:settled_legs"`
		Expected int64 `gorm:"column:expected_legs"`
	}
	// Counted over fee settlements, not leg statuses: statuses change under reorg, settlements do not.
	if err := tx.Raw(`
		SELECT (
		    SELECT count(*)
		      FROM evm_sweep_fee_settlements AS settlement
		     WHERE settlement.fee_reservation_id = reservation.id
		) AS settled_legs,
		CASE
		    WHEN reservation.native_plan_id IS NOT NULL THEN 1
		    ELSE (
		        SELECT count(*)
		          FROM evm_sweep_erc20_plan_legs AS leg
		         WHERE leg.erc20_plan_id = reservation.erc20_plan_id
		           AND leg.blockchain_id = reservation.blockchain_id
		    )
		END AS expected_legs
		  FROM evm_sweep_fee_reservations AS reservation
		 WHERE reservation.id = ?
	`, state.Evidence.feeReservation.ID).Scan(&counts).Error; err != nil {
		return false, fmt.Errorf("count settled EVM sweep legs: %w", err)
	}
	if counts.Expected <= 0 || counts.Settled < counts.Expected {
		return false, nil
	}

	// All-zero legs have no posting, so the hold is consumed with none: a zero fee is still a charged fee.
	var charged struct {
		PostingID *uuid.UUID `gorm:"column:posting_id"`
	}
	if err := tx.Raw(`
		SELECT project_asset_posting_id AS posting_id
		  FROM evm_sweep_fee_settlements
		 WHERE fee_reservation_id = ? AND project_asset_posting_id IS NOT NULL
		 ORDER BY settled_at DESC, created_at DESC
		 LIMIT 1
	`, state.Evidence.feeReservation.ID).Scan(&charged).Error; err != nil {
		return false, fmt.Errorf("find the EVM sweep fee posting to consume with: %w", err)
	}
	result := tx.Exec(`
		UPDATE evm_sweep_fee_reservations
		   SET status = 'consumed', settlement_posting_id = ?,
		       terminal_at = ?, updated_at = ?
		 WHERE id = ? AND status = 'active'
	`, charged.PostingID, now, now, state.Evidence.feeReservation.ID)
	if result.Error != nil {
		if isSweepFeeCeilingViolation(result.Error) {
			return false, ErrSweepFeeExceedsHold
		}
		return false, fmt.Errorf("consume EVM sweep fee hold: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return false, ErrSweepSettlementConflict
	}
	return true, nil
}

func markSweepItemSettled(
	tx *gorm.DB,
	state sweepBroadcastState,
	now time.Time,
) error {
	result := tx.Exec(`
		UPDATE evm_sweep_items
		   SET status = 'settled', updated_at = ?
		 WHERE id = ? AND session_id = ?
		   AND blockchain_id = ? AND status = 'reserved'
	`, now, state.Item.ItemID, state.Session.SessionID,
		state.Session.BlockchainID)
	return requireOneRow(result, "settle EVM sweep item", ErrSweepSettlementConflict)
}

// Pinned by the schema for the item's skip and the hold's release alike.
const failedTopUpReason = "gas_top_up_failed"

// The top-up's fee is already its own settlement row; the item is skipped, so a later session re-plans it.
func endFailedTopUpPlan(
	tx *gorm.DB,
	state sweepBroadcastState,
	workerID string,
	now time.Time,
) error {
	result := tx.Exec(`
		UPDATE evm_sweep_items
		   SET status = 'skipped', skip_reason_code = ?, updated_at = ?
		 WHERE id = ? AND session_id = ? AND blockchain_id = ? AND status = 'reserved'
	`, failedTopUpReason, now, state.Item.ItemID, state.Session.SessionID,
		state.Session.BlockchainID)
	if err := requireOneRow(
		result, "skip the item of a failed gas top-up", ErrSweepSettlementConflict,
	); err != nil {
		return err
	}
	result = tx.Exec(`
		UPDATE evm_sweep_fee_reservations
		   SET status = 'released', release_reason_code = ?, released_by = ?,
		       terminal_at = ?, updated_at = ?
		 WHERE id = ? AND evm_sweep_item_id = ? AND status = 'active'
	`, failedTopUpReason, workerID, now, now,
		state.Evidence.feeReservation.ID, state.Item.ItemID)
	return requireOneRow(
		result, "release the hold of a failed gas top-up", ErrSweepSettlementConflict,
	)
}

const sweepExecutionFailedReason = "protocol_execution_failed"

// operator_attention, not 'failed': 'failed' means never reached the chain and is refused here.
func parkFailedSweepExecution(
	tx *gorm.DB,
	state sweepBroadcastState,
	now time.Time,
) error {
	result := tx.Exec(`
		UPDATE evm_sweep_leg_executions
		   SET status = 'operator_attention',
		       attention_reason_code = '`+sweepExecutionFailedReason+`',
		       attention_requested_at = ?, updated_at = ?
		 WHERE id = ? AND evm_sweep_item_id = ? AND session_id = ?
		   AND blockchain_id = ?
		   AND status = 'broadcast'
	`, now, now, state.Execution.ExecutionID, state.Item.ItemID,
		state.Session.SessionID,
		state.Session.BlockchainID)
	return requireOneRow(
		result, "park the failed EVM sweep leg execution", ErrSweepSettlementConflict,
	)
}

func confirmSweepNonceAllocation(
	tx *gorm.DB,
	state sweepBroadcastState,
	now time.Time,
) error {
	result := tx.Exec(`
		UPDATE evm_sweep_nonce_allocations
		   SET status = 'confirmed', terminal_at = ?, updated_at = ?
		 WHERE id = ? AND nonce_state_id = ?
		   AND evm_sweep_leg_execution_id = ? AND blockchain_id = ?
		   AND allocation_fencing_token = ? AND status = 'broadcast'
	`, now, now, state.Allocation.ID, state.NonceState.ID,
		state.Execution.ExecutionID, state.Session.BlockchainID,
		state.Allocation.AllocationFence)
	return requireOneRow(
		result, "confirm EVM sweep nonce allocation", ErrSweepSettlementConflict,
	)
}

func markSweepExecutionSettled(
	tx *gorm.DB,
	state sweepBroadcastState,
	now time.Time,
) error {
	result := tx.Exec(`
		UPDATE evm_sweep_leg_executions
		   SET status = 'settled', updated_at = ?
		 WHERE id = ? AND evm_sweep_item_id = ? AND session_id = ?
		   AND blockchain_id = ?
		   AND status = 'broadcast'
	`, now, state.Execution.ExecutionID, state.Item.ItemID,
		state.Session.SessionID,
		state.Session.BlockchainID)
	return requireOneRow(
		result, "settle EVM sweep leg execution", ErrSweepSettlementConflict,
	)
}

// Matched on text: the guard raises plain 23514, shared with every CHECK. A test pins the text.
const sweepFeeCeilingMessage = "consumed EVM sweep fee reservation requires " +
	"its own fee settlements within the reserved maximum"

const sweepFeeSettlementCeilingMessage = "exceed their reserved maximum"

func isSweepFeeCeilingViolation(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), sweepFeeCeilingMessage) ||
		strings.Contains(err.Error(), sweepFeeSettlementCeilingMessage)
}

func normalizeSweepSettlementError(err error) error {
	if err == nil {
		return nil
	}
	for _, sentinel := range []error{
		context.Canceled,
		context.DeadlineExceeded,
		ErrNoSweepSettlement,
		ErrSweepFeeExceedsHold,
		ErrSweepSettlementConflict,
	} {
		if errors.Is(err, sentinel) {
			return sentinel
		}
	}
	switch normalized := normalizeExecutionError(err); normalized {
	case ErrExecutionUnavailable, ErrPolicyUnavailable, ErrCheckpointUnavailable:
		return ErrExecutionUnavailable
	default:
		return ErrSweepSettlementConflict
	}
}
