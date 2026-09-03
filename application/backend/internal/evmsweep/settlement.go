package evmsweep

import (
	"context"
	"errors"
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
	// ErrSweepFeeExceedsHold means the confirmed network fee is larger than the
	// hold frozen at planning time. The database refuses to consume it and the
	// case needs an operator, never a silent top-up.
	ErrSweepFeeExceedsHold = errors.New(
		"confirmed EVM sweep network fee exceeds its reserved maximum",
	)
)

// SweepSettlementResult is safe to log: it carries durable identities only.
type SweepSettlementResult struct {
	ExecutionID        uuid.UUID
	ChainTransactionID uuid.UUID
	Linked             bool
	// Settled means this pass reached a terminal ACCOUNTING decision for the
	// leg: the fee it really burned is charged and the hold is answered for. It
	// does NOT mean the sweep delivered — read Failed for that.
	Settled bool
	// ItemSettled reports that this was the LAST leg of its plan: the fee hold
	// closed and the sweep item reached its terminal status, which is what
	// releases the source address for a later session.
	ItemSettled bool
	// Failed reports that the chain executed this leg and REFUSED it. The fee
	// was still burned and is still charged; nothing was swept, the leg is
	// parked for an operator, and no dependent leg is unlocked.
	Failed bool
}

// SettleNextCanonicalSweep links one broadcast sweep leg to the canonical
// transaction carrying its exact signed hash, then settles it once the shared
// confirmation runtime has proved that transaction confirmed.
//
// It never queries a node. Principal is an internal custody movement posted by
// canonical ingestion on both sides, so settlement posts nothing itself: it
// consumes the native fee hold against the exact fee posting ingestion already
// wrote, confirms the shared nonce allocation, and marks the leg settled.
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

		// A link first written against an already-confirmed transaction is
		// ORDINARY, not an incident: findSweepSettlementCandidate orders
		// confirmed candidates first and settles one leg per tick, so any lane
		// with more than a handful of broadcast legs links most of them after
		// they confirmed. The treasury credit is not lost -- the confirmation
		// worker's claim predicate re-claims a 'confirmed' transaction that owns
		// an unposted effect (internal/confirmationworker/processor.go, the
		// state = 'confirmed' arm, proven by late_link_test.go), so the link
		// written here is picked up on the next drain and the effect posts.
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
				// The leg's destination. On every family whose fee payer is the
				// signer this argument is ignored; on Solana it is the treasury,
				// which is both the fee payer and where the money is going.
				state.Execution.DestinationAddress,
			) {
			return ErrSweepSettlementConflict
		}

		posting, err := lockSweepFeePosting(tx, state, candidate)
		if err != nil {
			return err
		}
		if posting.ID == uuid.Nil {
			// Canonical ingestion has not written the fee posting yet. The next
			// pass settles; nothing is charged in the meantime.
			return nil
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
		// THE VERDICT, finally read. `transaction.succeeded IS NOT NULL` in the
		// claim above says the scanner REACHED a verdict; it says nothing about
		// what the verdict was, and IS NOT NULL is true for FALSE. A Tron
		// REVERT/OUT_OF_ENERGY therefore reached exactly this line and was marked
		// `settled` — which on a two-leg TRC-20 plan is the signal
		// gasTopUpLegSettled reads to release the token leg. The token transfer
		// would then be signed against a source address the failed top-up never
		// funded, spend a second fee out of the same hold, and fail as well.
		//
		// The claim predicate is deliberately unchanged. Narrowing it to
		// `succeeded = TRUE` would make every failed leg unclaimable and therefore
		// stranded: hold active forever, item pinned on the address lane, session
		// unable to complete, and the whole asset silently unsweepable.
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
		consumed, err := consumeSweepFeeHold(tx, state, posting.ID, now)
		if err != nil {
			return err
		}
		// The hold is consumed exactly when every leg the plan called for has
		// charged its fee, so that is also the moment this item's sweep ends.
		// Ending it is what frees the address: until migration 71 the item
		// stayed 'reserved' forever and uq_evm_sweep_items_active_lane kept the
		// address out of every later session, so an address swept once, ever.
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
// address this leg was planned and signed against, before its fee is charged.
//
// It was strings.EqualFold, which is the correct equality for EVM and the wrong
// one for Tron: base58check is case-significant, so two addresses differing only
// in case are two different addresses and folding them together lets a leg settle
// against a sender that is not its source. EqualFold never fails loudly for
// that — it is symmetric, so it just quietly means less than the check intended.
//
// An unknown protocol is a refusal rather than a fallback comparison. Reaching
// here with one means the intent's family and this package's profiles have
// drifted apart, and guessing the fold at that point is guessing which of two
// different addresses the money went to.
//
// # Which address the sender IS
//
// On an account-model chain the address that signs is the address that pays, so
// the canonical sender is the leg's source and comparing the two is a real
// custody proof.
//
// On Solana it is not. internal/chainsync/solana's decoder records message
// account zero -- the FEE PAYER -- as sender_address, deliberately, because a
// Solana transaction names no sender: it has a fee payer and a set of per-account
// deltas. On a consolidation the fee payer is the TREASURY, so comparing it to
// the deposit wallet compares two addresses that are correct and different, and
// every Solana sweep would fail settlement as an ordinary conflict: the hold
// stays active, the item stays reserved, its address stays off the lane, and the
// lane reports no work rather than an error.
//
// So the family decides which address to expect, and feePayer is the leg's
// destination, which on a consolidation IS the treasury. It is a separate
// parameter rather than derived here because this function has no row to read it
// from, and defaulting it would silently accept whichever address the caller
// happened to pass.
func sweepSettlementSenderMatches(protocol, sender, source, feePayer string) bool {
	profile, err := sweepIntentProfile(protocol)
	if err != nil {
		return false
	}
	expected := source
	if profile.FeePayerIsSeparate {
		expected = feePayer
	}
	// An empty expectation would make the comparison meaningless rather than
	// strict: chain_transactions only CHECKs that the trimmed sender is
	// non-empty, so nothing downstream would notice.
	if strings.TrimSpace(expected) == "" {
		return false
	}
	return profile.sameAddress(strings.TrimSpace(sender), expected)
}

// sweepIntentProfile resolves an evm_sweep_signed_transaction_intents.protocol
// value to its family profile.
//
// That column speaks a DIFFERENT vocabulary from profileFor: migration 35 CHECKs
// it against ('evm','tron') while profileFor is keyed by CAIP-2 namespace, where
// the EVM family is spelled 'eip155'. The two agree on 'tron' and nowhere else,
// so handing the column straight to profileFor refuses every EVM leg -- silently,
// because the refusal arrives as an ordinary settlement conflict and a lane that
// never settles looks exactly like a lane with nothing to settle.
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

// lockSweepFeePosting finds the exact native-fee posting canonical ingestion
// wrote for this transaction. Returning uuid.Nil means ingestion has not posted
// yet, which is an ordinary wait rather than a conflict.
// sweepFeePosting is the exact native-fee debit canonical ingestion wrote for
// one leg, with the amount the hold is charged.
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
// hold. It is the fan-out a two-leg sweep needs: the hold covers the aggregate
// of both legs, so no single leg may consume it, and the database refuses the
// insert once the running total would exceed what was reserved.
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
		posting.ID, state.Session.ProjectID, state.Session.BlockchainID,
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
// settled, and does nothing before then. Consuming early would release the
// money the remaining leg still has to spend; the commit-time barrier enforces
// the same rule from the other side.
//
// It reports whether it actually consumed, because that answer is also the
// answer to "did this item's sweep finish": migration 71 admits the item's
// terminal status only against a consumed hold, and only the consuming pass may
// write it.
func consumeSweepFeeHold(
	tx *gorm.DB,
	state sweepBroadcastState,
	postingID uuid.UUID,
	now time.Time,
) (bool, error) {
	var counts struct {
		Settled  int64 `gorm:"column:settled_legs"`
		Expected int64 `gorm:"column:expected_legs"`
	}
	// Counted over fee settlements, matching the commit-time barrier. A leg's
	// status is mutable — a reorg moves it back out of settled — while its fee
	// settlement is immutable evidence that money actually left.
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

	result := tx.Exec(`
		UPDATE evm_sweep_fee_reservations
		   SET status = 'consumed', settlement_posting_id = ?,
		       terminal_at = ?, updated_at = ?
		 WHERE id = ? AND status = 'active'
	`, postingID, now, now, state.Evidence.feeReservation.ID)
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

// markSweepItemSettled gives a finished item its terminal status, which is what
// takes its address out of uq_evm_sweep_items_active_lane and lets a later
// session enrol the same wallet again.
//
// The `status = 'reserved'` predicate is the fence: a second pass over an
// already-settled item affects no row and is reported as a conflict rather than
// silently succeeding. Migration 71's trigger re-proves the consumed hold, so a
// writer that reached here on a still-active hold is refused by the database.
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
	if result.Error != nil {
		return fmt.Errorf("settle EVM sweep item: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrSweepSettlementConflict
	}
	return nil
}

// sweepExecutionFailedReason is what an operator reads on a parked leg. It is
// the same code the withdrawal lanes use for the identical chain verdict
// (tronoutbound, xrploutbound, solanaoutbound), so one search finds every
// landed-but-failed money path rather than one per lane.
//
// ck_evm_sweep_leg_executions_terminal_shape requires a non-blank reason and a
// request timestamp for `operator_attention`, which is the schema saying a
// parked row must state why it was parked.
const sweepExecutionFailedReason = "protocol_execution_failed"

// parkFailedSweepExecution is the terminal for a leg the chain executed and
// REFUSED: included in a block, charged in full, delivering nothing.
//
// `operator_attention` rather than a new status, because the schema already
// admits exactly this shape and has since migration 36 — the parked arm of
// assert_evm_sweep_execution_parent_consistency accepts a planned session, an
// item that is reserved or settled, and a hold that is active or consumed,
// which is every combination a failed leg can leave behind:
//
//   - a single-leg plan charges its only fee, so the hold consumes and the item
//     settles; the address leaves the lane and a later deposit sweeps again.
//   - the token leg of a two-leg plan charges the second of two fees, same
//     ending, with its already-settled top-up beside it.
//   - the TOP-UP leg of a two-leg plan charges one of two, so the hold stays
//     active and the item stays reserved. That is the case a human has to own:
//     the treasury paid for gas that was never delivered, and the token leg is
//     not unlocked because gasTopUpLegSettled counts `settled` and this is not
//     it.
//
// `failed` is deliberately NOT used. Migration 36 refuses it outright for a
// nonce-bearing execution ('nonce-bearing EVM sweep execution cannot be failed
// or cancelled'), and the parent barrier treats `failed` as a leg that never
// reached the chain — which is the opposite of what happened here.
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
	if result.Error != nil {
		return fmt.Errorf("park the failed EVM sweep leg execution: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrSweepSettlementConflict
	}
	return nil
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
	if result.Error != nil {
		return fmt.Errorf("confirm EVM sweep nonce allocation: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrSweepSettlementConflict
	}
	return nil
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
	if result.Error != nil {
		return fmt.Errorf("settle EVM sweep leg execution: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrSweepSettlementConflict
	}
	return nil
}

// sweepFeeCeilingMessage is the exact text the fee-ceiling guard raises.
//
// It is a constant, and a test asserts the migrations still raise it, because
// matching on message text is the only option here and it has already broken
// once. The guard raises ERRCODE 23514, which is plain check_violation and is
// shared with every other CHECK in the schema — classifying on the code alone
// would report unrelated constraint failures as a fee overrun, which is worse
// than missing one.
//
// # What went wrong before
//
// This matched "requires an exact native-fee debit", the wording migration 28
// used. Migrations 33 and 36 each REPLACED the whole function and reworded it,
// and nothing connected the Go string to the SQL one — so against the live
// schema a genuine fee overrun stopped normalizing to ErrSweepFeeExceedsHold
// and surfaced as a generic error. The caller could no longer tell a policy
// refusal needing an operator from a transient fault worth retrying.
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
