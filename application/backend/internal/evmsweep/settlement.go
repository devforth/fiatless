package evmsweep

import (
	"context"
	"errors"
	"fiatless/internal/ledger"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	ErrNoSweepSettlement = errors.New("no EVM sweep settlement work")
	// ErrSweepSettlementConflict means persisted evidence contradicts what
	// settlement expected. It is never retried blindly.
	ErrSweepSettlementConflict = errors.New(
		"EVM sweep settlement conflicts with persisted evidence",
	)
	// ErrSweepFeeExceedsHold means the confirmed network fee exceeds the hold
	// frozen at planning time; the database refuses it and an operator is needed.
	ErrSweepFeeExceedsHold = errors.New(
		"confirmed EVM sweep network fee exceeds its reserved maximum",
	)
)

// SweepSettlementResult is safe to log: it carries durable identities only.
type SweepSettlementResult struct {
	ExecutionID        uuid.UUID
	ChainTransactionID uuid.UUID
	Linked             bool
	// Settled means this pass reached a terminal accounting decision for the
	// leg: its fee is charged and the hold answered for. Read Failed for delivery.
	Settled bool
	// ItemSettled reports this was the last leg of its plan: the hold closed and
	// the item reached its terminal status, which releases the source address.
	ItemSettled bool
	// Failed reports the chain executed and refused this leg: the fee is still
	// charged, nothing was swept, the leg is parked, no dependent leg unlocks.
	Failed bool
}

// SettleNextCanonicalSweep links one broadcast sweep leg to the canonical
// transaction carrying its signed hash, then settles it once the confirmation
// runtime has confirmed that transaction. It never queries a node and posts
// nothing: principal is posted by canonical ingestion on both sides, so it only
// consumes the fee hold against the fee posting ingestion wrote.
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

	var result SweepSettlementResult
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		candidate, found, err := findSweepSettlementCandidate(tx, allowed)
		if err != nil {
			return err
		}
		if !found {
			return ErrNoSweepSettlement
		}
		// Resolve the full locator (including live attempt status) before
		// taking the shared money-path locks.
		locator, err := locateSweepBroadcast(tx, sweepSettlementLocator(candidate))
		if err != nil {
			return err
		}
		state, err := lockSweepBroadcastState(tx, s, locator, false)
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

		// Visibility first: canonical ingestion only posts effects for a
		// project that already owns the transaction.
		if err := ensureSweepTransactionRole(tx, candidate, now); err != nil {
			return err
		}
		linked, err := ensureSweepTransactionLink(tx, state, candidate, workerID, now)
		if err != nil {
			return err
		}
		result.Linked = linked

		// Linking after the transaction already confirmed is ordinary: confirmed
		// candidates sort first and one leg settles per tick. The credit is not
		// lost; the confirmation worker re-claims a 'confirmed' transaction that
		// owns an unposted effect (internal/confirmationworker/processor.go).
		if candidate.TransactionState != "confirmed" {
			// Detected and confirming transactions are linked so ingestion can
			// admit the treasury side, but they consume no hold.
			return nil
		}
		if !candidate.TransactionHasOutcome ||
			candidate.TransactionConfirmedAt == nil ||
			strings.TrimSpace(candidate.TransactionFee) == "" ||
			!sweepSettlementSenderMatches(
				state.Intent.Protocol,
				candidate.TransactionSender,
				state.Execution.SourceAddress,
				// Ignored where the fee payer is the signer; on Solana the
				// treasury is both fee payer and destination.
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
			// A free leg (staked or free bandwidth on Tron): there is no fee
			// effect for ingestion to post, so waiting for the posting is
			// waiting forever. The settlement records the zero it charged with
			// no posting behind it (migration 27).
			posting = sweepFeePosting{Amount: "0"}
		}
		// Charge this leg's fee to the shared hold before the leg leaves
		// broadcast, then close the hold only if this was the last leg.
		if err := recordSweepFeeSettlement(
			tx, state, posting, workerID, now); err != nil {
			return err
		}
		if err := confirmSweepNonceAllocation(tx, state, now); err != nil {
			return err
		}
		// The verdict. `succeeded IS NOT NULL` in the claim only says the scanner
		// reached one, and is true for FALSE: a reverted leg must park, not
		// settle, or gasTopUpLegSettled would release a token leg the top-up
		// never funded. The claim predicate stays wide: narrowing it to
		// succeeded = TRUE would strand every failed leg with its hold active.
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
		// The hold is consumed exactly when every leg has charged its fee, and
		// that ends the item's sweep, which frees the address from
		// uq_evm_sweep_items_active_lane for a later session.
		if consumed {
			if err := markSweepItemSettled(tx, state, now); err != nil {
				return err
			}
			result.ItemSettled = true
		}
		result.Settled = true
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrNoSweepSettlement) {
			return SweepSettlementResult{}, ErrNoSweepSettlement
		}
		return SweepSettlementResult{}, normalizeSweepSettlementError(err)
	}
	return result, nil
}

// sweepSettlementSenderMatches proves the confirmed transaction was sent by the
// address this leg was signed against, with the family's own equality
// (base58check is case-significant, so EqualFold is wrong off EVM). An unknown
// protocol is a refusal, not a fallback. On Solana the canonical sender is the
// fee payer (message account zero), which on a consolidation is the treasury,
// so the family decides which address to expect; feePayer is the leg's
// destination, passed in because this function has no row to read it from.
func sweepSettlementSenderMatches(protocol, sender, source, feePayer string) bool {
	profile, err := sweepIntentProfile(protocol)
	if err != nil {
		return false
	}
	expected := source
	if profile.FeePayerIsSeparate {
		expected = feePayer
	}
	// An empty expectation would make the comparison meaningless, not strict.
	if strings.TrimSpace(expected) == "" {
		return false
	}
	return profile.sameAddress(strings.TrimSpace(sender), expected)
}

// sweepIntentProfile resolves an evm_sweep_signed_transaction_intents.protocol
// value to its family profile. The column spells the EVM family 'evm' while
// profileFor is keyed by CAIP-2 namespace ('eip155'); handing it straight to
// profileFor refuses every EVM leg as an ordinary settlement conflict.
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
	ProjectID              uuid.UUID  `gorm:"column:project_id"`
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
}

// findSweepSettlementCandidate joins a broadcast leg to the canonical
// transaction carrying its immutable signed hash. The hash lives on the signed
// intent, never on the execution, so the join goes through it.
func findSweepSettlementCandidate(
	tx *gorm.DB,
	networkIDs []uuid.UUID,
) (sweepSettlementCandidate, bool, error) {
	var candidate sweepSettlementCandidate
	result := tx.Raw(`
		SELECT execution.id AS execution_id,
		       execution.evm_sweep_item_id AS item_id,
		       execution.session_id, execution.project_id,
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
		       transaction.confirmed_at AS transaction_confirmed_at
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
		 ORDER BY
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
		ProjectID:    candidate.ProjectID,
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

// ensureSweepTransactionRole grants project visibility for the canonical
// transaction. role='sweep' is reserved for exactly this.
func ensureSweepTransactionRole(
	tx *gorm.DB,
	candidate sweepSettlementCandidate,
	now time.Time,
) error {
	if err := tx.Exec(`
		INSERT INTO project_chain_transaction_roles (
			project_id, chain_transaction_id, blockchain_id, role, created_at
		) VALUES (?, ?, ?, 'sweep', ?)
		ON CONFLICT DO NOTHING
	`, candidate.ProjectID, candidate.TransactionID,
		candidate.BlockchainID, now).Error; err != nil {
		return fmt.Errorf("grant EVM sweep transaction visibility: %w", err)
	}
	var present int64
	if err := tx.Raw(`
		SELECT count(*) FROM project_chain_transaction_roles
		 WHERE project_id = ? AND chain_transaction_id = ? AND role = 'sweep'
	`, candidate.ProjectID, candidate.TransactionID).Scan(&present).Error; err != nil {
		return fmt.Errorf("verify EVM sweep transaction visibility: %w", err)
	}
	if present != 1 {
		return ErrSweepSettlementConflict
	}
	return nil
}

// ensureSweepTransactionLink writes the durable settlement provenance once.
// Canonical ingestion reads it to admit the treasury side of the transfer,
// which owns no deposit wallet and would otherwise never post.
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
			chain_transaction_id, project_id, blockchain_id, tx_hash,
			source_address, destination_address, linked_by, linked_at, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, uuid.New(), candidate.ExecutionID, candidate.IntentID,
		candidate.TransactionID, candidate.ProjectID, candidate.BlockchainID,
		candidate.TxHash, state.Execution.SourceAddress,
		state.Execution.DestinationAddress, workerID, now, now).Error; err != nil {
		return false, fmt.Errorf("link EVM sweep settlement transaction: %w", err)
	}
	return true, nil
}

// sweepFeePosting is the native-fee debit canonical ingestion wrote for one
// leg, with the amount the hold is charged.
type sweepFeePosting struct {
	ID     uuid.UUID `gorm:"column:id"`
	Amount string    `gorm:"column:amount"`
}

// lockSweepFeePosting finds that posting for this transaction; uuid.Nil means
// ingestion has not posted yet, an ordinary wait rather than a conflict.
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
		   AND posting.project_id = ?
		   AND posting.project_asset_account_id = ?
		   AND posting.role = 'network_fee'
		   AND posting.direction = 'debit'
		 ORDER BY posting.created_at, posting.id
		 LIMIT 1
		 FOR UPDATE OF posting
	`, candidate.TransactionID, candidate.ProjectID,
		state.Evidence.feeReservation.ProjectAssetAccountID).Scan(&posting)
	if result.Error != nil {
		return sweepFeePosting{}, fmt.Errorf("lock EVM sweep fee posting: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return sweepFeePosting{}, nil
	}
	return posting, nil
}

// recordSweepFeeSettlement charges one leg's confirmed fee against the shared
// hold; the database refuses the insert once the running total would exceed
// what was reserved.
func recordSweepFeeSettlement(
	tx *gorm.DB,
	state sweepBroadcastState,
	posting sweepFeePosting,
	workerID string,
	now time.Time,
) error {
	result := tx.Exec(`
		INSERT INTO evm_sweep_fee_settlements (
			id, fee_reservation_id, evm_sweep_leg_execution_id,
			project_asset_posting_id, project_id, blockchain_id, amount,
			settled_by, settled_at, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?::numeric, ?, ?, ?)
		ON CONFLICT (evm_sweep_leg_execution_id) DO NOTHING
	`, uuid.New(), state.Evidence.feeReservation.ID, state.Execution.ExecutionID,
		nullableUUID(posting.ID), state.Session.ProjectID, state.Session.BlockchainID,
		posting.Amount, workerID, now, now)
	if result.Error != nil {
		if isSweepFeeCeilingViolation(result.Error) {
			return ErrSweepFeeExceedsHold
		}
		return fmt.Errorf("record EVM sweep fee settlement: %w", result.Error)
	}
	return nil
}

// consumeSweepFeeHold closes the hold once every leg the plan called for has
// settled; consuming early would release money the remaining leg still spends.
// It reports whether it consumed, because only the consuming pass may write the
// item's terminal status.
func nullableUUID(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil {
		return nil
	}
	return &id
}

func consumeSweepFeeHold(
	tx *gorm.DB,
	state sweepBroadcastState,
	now time.Time,
) (bool, error) {
	var counts struct {
		Settled  int64 `gorm:"column:settled_legs"`
		Expected int64 `gorm:"column:expected_legs"`
	}
	// Counted over fee settlements, like the commit-time barrier: a leg's status
	// is mutable under reorg, a fee settlement is immutable evidence.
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

	// Consumed with the last posting that charged it. A hold whose every leg
	// settled at zero has no posting to name and is consumed with none
	// (migration 27): the invariant is "consumed exactly when every leg has
	// charged its fee", and a fee of zero is a charged fee.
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

// markSweepItemSettled gives a finished item its terminal status, which frees
// its address from uq_evm_sweep_items_active_lane. `status = 'reserved'` is the
// fence: a second pass affects no row and reports a conflict.
func markSweepItemSettled(
	tx *gorm.DB,
	state sweepBroadcastState,
	now time.Time,
) error {
	result := tx.Exec(`
		UPDATE evm_sweep_items
		   SET status = 'settled', updated_at = ?
		 WHERE id = ? AND session_id = ? AND project_id = ?
		   AND blockchain_id = ? AND status = 'reserved'
	`, now, state.Item.ItemID, state.Session.SessionID,
		state.Session.ProjectID, state.Session.BlockchainID)
	return requireOneRow(result, "settle EVM sweep item", ErrSweepSettlementConflict)
}

// sweepExecutionFailedReason is the same code the withdrawal lanes use for this
// verdict (outbound.ProtocolExecutionFailed), so one search finds every
// landed-but-failed money path. ck_evm_sweep_leg_executions_terminal_shape
// requires a non-blank reason and a request timestamp for operator_attention.
const sweepExecutionFailedReason = "protocol_execution_failed"

// parkFailedSweepExecution is the terminal for a leg the chain executed and
// refused: included, charged in full, delivering nothing. It uses
// operator_attention because assert_evm_sweep_execution_parent_consistency
// admits that shape with the hold active or consumed, which covers every case a
// failed leg leaves; a failed top-up leaves the hold active and the item
// reserved, and that one needs a human. 'failed' is refused for a nonce-bearing
// execution and would mean a leg that never reached the chain.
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
		   AND project_id = ? AND blockchain_id = ?
		   AND status = 'broadcast'
	`, now, now, state.Execution.ExecutionID, state.Item.ItemID,
		state.Session.SessionID, state.Session.ProjectID,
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
		   AND project_id = ? AND blockchain_id = ?
		   AND status = 'broadcast'
	`, now, state.Execution.ExecutionID, state.Item.ItemID,
		state.Session.SessionID, state.Session.ProjectID,
		state.Session.BlockchainID)
	return requireOneRow(
		result, "settle EVM sweep leg execution", ErrSweepSettlementConflict,
	)
}

// sweepFeeCeilingMessage is the exact text the consume-time fee-ceiling guard
// raises. Matching on text is the only option: the guard raises plain 23514,
// shared with every CHECK, so classifying on the code would report unrelated
// failures as a fee overrun. A test pins the text against the migrations.
const sweepFeeCeilingMessage = "consumed EVM sweep fee reservation requires " +
	"its own fee settlements within the reserved maximum"

// sweepFeeSettlementCeilingMessage is the settlement-time trigger's wording
// (protect_evm_sweep_fee_settlement); the consume-time trigger says
// sweepFeeCeilingMessage. Both are the same overrun.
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
