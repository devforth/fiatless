package solanaoutbound

import (
	"context"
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

// Broadcast submits the exact encoded transaction and records what the cluster
// said.
//
// # Why a failed send does NOT requeue, unlike XRPL and Bitcoin
//
// Those two can retry immediately because a retry is mutually exclusive with the
// original — a reused sequence on XRPL, shared outpoints on Bitcoin. Solana has
// neither. A retry takes a FRESH blockhash and is a second, independently
// includable transaction, so requeuing now would either be refused by migration
// 46 (leaving the withdrawal stuck with a confusing error) or, without that
// guard, pay the withdrawal twice.
//
// So the withdrawal stays in `signing` and RecoverExpired resolves it once the
// blockhash has aged out — which is definitive, because no validator will accept
// an expired blockhash from anyone.
func (s *Store) Broadcast(
	ctx context.Context,
	prepared PreparedTransaction,
	send func(context.Context, string) (SendOutcome, string, error),
) (SendOutcome, error) {
	if s == nil || s.db == nil || ctx == nil || send == nil ||
		prepared.BroadcastAttemptID == uuid.Nil {
		return "", ErrInvalidStore
	}
	outcome, reference, sendErr := send(ctx, prepared.EncodedTransaction())
	if sendErr != nil && outcome != SendRejected {
		outcome = SendAmbiguous
	}
	switch outcome {
	case SendAccepted, SendRejected, SendAmbiguous:
	default:
		outcome = SendAmbiguous
	}

	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		safeCode := ""
		switch outcome {
		case SendRejected:
			safeCode = "node_rejected"
		case SendAmbiguous:
			safeCode = "send_outcome_unknown"
		}
		result := tx.Exec(`
			UPDATE outbound_broadcast_attempts
			   SET status = ?, provider_reference = NULLIF(?, ''),
			       safe_error_code = NULLIF(?, ''),
			       completed_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE id = ? AND attempt_token = ? AND status = 'started'
		`, string(outcome), reference, safeCode,
			prepared.BroadcastAttemptID, prepared.BroadcastAttemptToken)
		if result.Error != nil {
			return fmt.Errorf("record Solana broadcast outcome: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrStateConflict
		}
		if outcome != SendAccepted {
			// Deliberately left in `signing`. See the note above: only an expired
			// blockhash makes a retry safe here.
			return nil
		}
		moved := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'broadcast', tx_hash = ?, broadcast_at = clock_timestamp(),
			       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
			       updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'signing' AND lease_fencing_token = ?
		`, prepared.TxHash, prepared.WithdrawalID, prepared.WithdrawalFencingToken)
		if moved.Error != nil {
			return fmt.Errorf("mark Solana withdrawal broadcast: %w", moved.Error)
		}
		if moved.RowsAffected != 1 {
			return ErrStateConflict
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return outcome, nil
}

// IngestionHorizon is how far canonical ingestion has actually progressed,
// stated in both of Solana's counters.
//
// Slot is the scanner's own watermark: the newest slot it committed a block
// for. BlockHeight is that block's height, read from the node, and it is the
// counter a blockhash expiry is stated in. Nothing derives one from the other —
// see NodeRPC.BlockHeightAt.
type IngestionHorizon struct {
	Slot        uint64
	BlockHeight uint64
}

// IngestedSlot is the newest slot canonical ingestion has committed a block for.
//
// It is the checkpoint's own last block, not next_position - 1: a skipped slot
// advances next_position without producing a block, so the two disagree by
// however many slots the cluster's leaders missed.
func (s *Store) IngestedSlot(ctx context.Context, networkIDs []uuid.UUID) (uint64, error) {
	if s == nil || s.db == nil || ctx == nil || len(networkIDs) == 0 {
		return 0, ErrInvalidStore
	}
	var watermark struct {
		Position uint64 `gorm:"column:position"`
		Streams  int64  `gorm:"column:streams"`
	}
	// One healthy stream per configured network. A missing or halted checkpoint
	// contributes no watermark, and the count is what stops the remaining
	// networks' progress from standing in for it.
	result := s.db.WithContext(ctx).Raw(`
		SELECT COALESCE(min(block.position), 0) AS position, count(*) AS streams
		  FROM chain_sync_checkpoints AS checkpoint
		  JOIN chain_blocks AS block
		    ON block.id = checkpoint.last_block_id
		   AND block.blockchain_id = checkpoint.blockchain_id
		   AND block.status = 'canonical'
		 WHERE checkpoint.blockchain_id IN ?
		   AND checkpoint.stream = 'live:solana:canonical:v1'
		   AND checkpoint.scanner_stale IS FALSE
		   AND checkpoint.halted_at IS NULL
	`, networkIDs).Scan(&watermark)
	if result.Error != nil {
		return 0, fmt.Errorf("read the Solana ingestion watermark: %w", result.Error)
	}
	if watermark.Streams != int64(len(networkIDs)) {
		return 0, ErrStillLive
	}
	return watermark.Position, nil
}

// AdoptLanded moves a withdrawal whose signed transaction is ON CHAIN out of
// `signing` and into the settling path, keyed on the exact hash that landed.
//
// Without this the lane waits for a timeout to resolve a question the chain has
// already answered, and a timeout is the one thing that must never resolve it:
// the recovery path below decides a transaction is dead, and the transaction
// here is not.
//
// The signing lease is deliberately not required to have expired. An ambiguous
// send leaves the lease running for the rest of its duration, which outlasts the
// blockhash window it is racing.
func (s *Store) AdoptLanded(ctx context.Context, networkIDs []uuid.UUID) error {
	if s == nil || s.db == nil || ctx == nil || len(networkIDs) == 0 {
		return ErrInvalidStore
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var candidate struct {
			WithdrawalID uuid.UUID `gorm:"column:withdrawal_id"`
			Fence        int64     `gorm:"column:lease_fencing_token"`
			TxHash       string    `gorm:"column:tx_hash"`
		}
		result := tx.Raw(`
			SELECT withdrawal.id AS withdrawal_id, withdrawal.lease_fencing_token,
			       intent.tx_hash
			  FROM withdrawals AS withdrawal
			  JOIN signed_transaction_intents AS intent
			    ON intent.withdrawal_id = withdrawal.id
			   AND intent.blockchain_id = withdrawal.blockchain_id
			   AND intent.protocol = 'solana'
			  JOIN chain_transactions AS landed
			    ON landed.blockchain_id = withdrawal.blockchain_id
			   AND landed.tx_hash = intent.tx_hash
			   AND landed.state <> 'reverted'
			 WHERE withdrawal.blockchain_id IN ?
			   AND withdrawal.status = 'signing'
			   -- Nothing may be in flight. A worker that is mid-send moves
			   -- this row itself when its send answers, and adopting underneath
			   -- it wins nothing while turning that worker's own write into a
			   -- conflict it cannot explain. Two things prove nobody is acting:
			   -- the attempt is closed (the ambiguous-send case, true
			   -- immediately), or the lease has lapsed (the dead-worker case,
			   -- where the attempt stays open forever).
			   AND (
			       NOT EXISTS (
			           SELECT 1
			             FROM outbound_broadcast_attempts AS attempt
			            WHERE attempt.withdrawal_id = withdrawal.id
			              AND attempt.withdrawal_fencing_token = withdrawal.lease_fencing_token
			              AND attempt.status = 'started'
			       )
			       OR withdrawal.lease_expires_at IS NULL
			       OR withdrawal.lease_expires_at <= clock_timestamp()
			   )
			 ORDER BY intent.signing_generation DESC
			 LIMIT 1
			   FOR UPDATE OF withdrawal SKIP LOCKED
		`, networkIDs).Scan(&candidate)
		if result.Error != nil {
			return fmt.Errorf("find a landed Solana transaction: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrStillLive
		}
		adopted := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'broadcast', tx_hash = ?, broadcast_at = clock_timestamp(),
			       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
			       updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'signing' AND lease_fencing_token = ?
		`, candidate.TxHash, candidate.WithdrawalID, candidate.Fence)
		if adopted.Error != nil {
			return fmt.Errorf("adopt the landed Solana transaction: %w", adopted.Error)
		}
		if adopted.RowsAffected != 1 {
			return ErrStateConflict
		}
		return nil
	})
}

// RecoverExpired retires one signed transaction whose blockhash has aged out and
// which never reached the chain, releasing its holds so it can be signed again.
//
// # The three things that together make this a proof
//
//  1. The cluster's block height is past last_valid_block_height, so no validator
//     will ever accept that transaction again.
//  2. No canonical chain transaction carries its hash.
//  3. Canonical ingestion has READ PAST that same last_valid_block_height.
//
// The third is what makes the second mean anything. A scanner that is running,
// reporting in, and simply BEHIND is silent about a transaction for exactly the
// same reason an unincluded transaction is silent, so its silence proves nothing
// about blocks it has not read yet. Treating it as proof releases the holds on a
// payment that landed and signs a second one — and on this chain a second signing
// takes a fresh blockhash, which is a second independently includable
// transaction, so the customer is paid twice.
//
// Scanner freshness deliberately does NOT appear here. "Reported in recently" is
// a statement about the scanner's clock, never about which blocks it has read.
func (s *Store) RecoverExpired(
	ctx context.Context, owner string, networkIDs []uuid.UUID,
	currentHeight uint64, ingested IngestionHorizon, retryDelay time.Duration,
) error {
	if s == nil || s.db == nil || ctx == nil || owner == "" ||
		len(networkIDs) == 0 || currentHeight == 0 {
		return ErrInvalidStore
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var candidate struct {
			WithdrawalID uuid.UUID `gorm:"column:withdrawal_id"`
			Fence        int64     `gorm:"column:lease_fencing_token"`
		}
		result := tx.Raw(`
			SELECT withdrawal.id AS withdrawal_id, withdrawal.lease_fencing_token
			  FROM withdrawals AS withdrawal
			  JOIN solana_transaction_intents AS intent
			    ON intent.withdrawal_id = withdrawal.id
			   AND intent.blockchain_id = withdrawal.blockchain_id
			 WHERE withdrawal.blockchain_id IN ?
			   AND withdrawal.status = 'signing'
			   -- (1) every intent for this withdrawal has aged out. ALL, not any:
			   -- one still-valid blockhash means a transaction that can still land.
			   AND NOT EXISTS (
			       SELECT 1 FROM solana_transaction_intents AS live
			        WHERE live.withdrawal_id = withdrawal.id
			          AND live.last_valid_block_height >= ?
			   )
			   -- (2) nothing on chain carries any of their hashes.
			   AND NOT EXISTS (
			       SELECT 1
			         FROM signed_transaction_intents AS signed
			         JOIN chain_transactions AS transaction
			           ON transaction.blockchain_id = signed.blockchain_id
			          AND transaction.tx_hash = signed.tx_hash
			        WHERE signed.withdrawal_id = withdrawal.id
			          AND signed.protocol = 'solana'
			   )
			   -- (3) and ingestion has actually READ every block those hashes
			   -- could have appeared in. Absence is evidence only about blocks
			   -- that were read.
			   AND NOT EXISTS (
			       SELECT 1 FROM solana_transaction_intents AS unread
			        WHERE unread.withdrawal_id = withdrawal.id
			          AND unread.last_valid_block_height > ?
			   )
			   -- and the watermark that horizon was measured at is still the
			   -- scanner's own. A reorg rewinds the checkpoint, which un-reads
			   -- blocks that had been read.
			   AND EXISTS (
			       SELECT 1 FROM chain_sync_checkpoints AS checkpoint
			         JOIN chain_blocks AS block
			           ON block.id = checkpoint.last_block_id
			          AND block.blockchain_id = checkpoint.blockchain_id
			        WHERE checkpoint.blockchain_id = withdrawal.blockchain_id
			          AND checkpoint.stream = 'live:solana:canonical:v1'
			          AND checkpoint.scanner_stale IS FALSE
			          AND checkpoint.halted_at IS NULL
			          AND block.position >= ?
			   )
			 ORDER BY withdrawal.last_attempt_at
			 LIMIT 1
			   FOR UPDATE OF withdrawal SKIP LOCKED
		`, networkIDs, currentHeight, ingested.BlockHeight, ingested.Slot).Scan(&candidate)
		if result.Error != nil {
			return fmt.Errorf("find an expired Solana transaction: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrStillLive
		}

		released := tx.Exec(`
			UPDATE withdrawal_reservations
			   SET status = 'released', release_reason_code = 'blockhash_expired_without_inclusion',
			       released_by = ?, terminal_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE withdrawal_id = ? AND status = 'active'
		`, owner, candidate.WithdrawalID)
		if released.Error != nil {
			return fmt.Errorf("release the expired Solana holds: %w", released.Error)
		}
		requeued := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'queued',
			       next_attempt_at = clock_timestamp() + make_interval(secs => ? / 1000000.0),
			       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
			       last_error = 'blockhash_expired_without_inclusion',
			       last_error_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'signing' AND lease_fencing_token = ?
		`, retryDelay.Microseconds(), candidate.WithdrawalID, candidate.Fence)
		if requeued.Error != nil {
			return fmt.Errorf("requeue the expired Solana withdrawal: %w", requeued.Error)
		}
		if requeued.RowsAffected != 1 {
			return ErrStateConflict
		}
		return nil
	})
}

// protocolExecutionFailed is the failure code an included-but-failed withdrawal
// takes, and it is not a free choice: migration 45's fee-settlement branch admits
// a `failed` withdrawal only when its failure_code is exactly this string, so any
// chain-flavoured code makes the fee posting unpostable and the lane cannot
// finish. What the chain actually said belongs in the message.
const protocolExecutionFailed = "protocol_execution_failed"

type settlementCandidate struct {
	WithdrawalID  uuid.UUID `gorm:"column:withdrawal_id"`
	ProjectID     uuid.UUID `gorm:"column:project_id"`
	BlockchainID  uuid.UUID `gorm:"column:blockchain_id"`
	ChainAssetID  uuid.UUID `gorm:"column:chain_asset_id"`
	TransactionID uuid.UUID `gorm:"column:transaction_id"`
	TxHash        string    `gorm:"column:tx_hash"`
	FeeText       string    `gorm:"column:fee"`
	Succeeded     bool      `gorm:"column:succeeded"`
}

// SettleNext posts the ledger side of one settled Solana withdrawal.
//
// `succeeded IS NOT NULL` asks only that the scanner reached a VERDICT, which is
// all a claim may ask. Which verdict it reached decides confirmed versus failed,
// and that is read from candidate.Succeeded below — reading it in the predicate
// would leave every failed inclusion unclaimable, which is not a safe state but
// the worst one available: the transaction rolls back, the row stays claimable,
// the task errors on every cycle, and the holds never resolve.
func (s *Store) SettleNext(ctx context.Context, owner string) error {
	if s == nil || s.db == nil || ctx == nil || owner == "" {
		return ErrInvalidStore
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var candidate settlementCandidate
		result := tx.Raw(`
			SELECT withdrawal.id AS withdrawal_id, withdrawal.project_id,
			       withdrawal.blockchain_id, withdrawal.chain_asset_id,
			       transaction.id AS transaction_id,
			       transaction.tx_hash, transaction.fee::text AS fee,
			       transaction.succeeded
			  FROM withdrawals AS withdrawal
			  JOIN signed_transaction_intents AS intent
			    ON intent.withdrawal_id = withdrawal.id
			   AND intent.blockchain_id = withdrawal.blockchain_id
			   AND intent.protocol = 'solana'
			  JOIN chain_transactions AS transaction
			    ON transaction.blockchain_id = withdrawal.blockchain_id
			   AND transaction.tx_hash = intent.tx_hash
			   AND transaction.state = 'confirmed'
			 WHERE withdrawal.status IN ('broadcast', 'confirming')
			   AND transaction.succeeded IS NOT NULL
			   AND transaction.fee IS NOT NULL
			   AND EXISTS (
			       SELECT 1 FROM withdrawal_reservations AS hold
			        WHERE hold.withdrawal_id = withdrawal.id AND hold.status = 'active'
			   )
			 ORDER BY intent.signing_generation DESC
			 LIMIT 1
			   FOR UPDATE OF withdrawal SKIP LOCKED
		`).Scan(&candidate)
		if result.Error != nil {
			return fmt.Errorf("claim a Solana settlement: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrStillLive
		}

		now, err := databaseTime(tx)
		if err != nil {
			return err
		}
		linked := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'confirming', chain_transaction_id = ?, tx_hash = ?,
			       updated_at = ?
			 WHERE id = ? AND status IN ('broadcast', 'confirming')
		`, candidate.TransactionID, candidate.TxHash, now, candidate.WithdrawalID)
		if linked.Error != nil {
			return fmt.Errorf("link the Solana withdrawal: %w", linked.Error)
		}
		if linked.RowsAffected != 1 {
			return ErrStateConflict
		}
		role := models.ProjectChainTransactionRole{
			ProjectID: candidate.ProjectID, ChainTransactionID: candidate.TransactionID,
			BlockchainID: candidate.BlockchainID,
			Role:         models.ProjectTransactionSourceWithdrawal, CreatedAt: now,
		}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).
			Omit(clause.Associations).Create(&role).Error; err != nil {
			return fmt.Errorf("link the Solana withdrawal project role: %w", err)
		}

		var holds []struct {
			ID                    uuid.UUID `gorm:"column:id"`
			ProjectAssetAccountID uuid.UUID `gorm:"column:project_asset_account_id"`
			ChainAssetID          uuid.UUID `gorm:"column:chain_asset_id"`
			Purpose               string    `gorm:"column:purpose"`
			Amount                string    `gorm:"column:amount"`
		}
		if err := tx.Raw(`
			SELECT id, project_asset_account_id, chain_asset_id, purpose,
			       amount::text AS amount
			  FROM withdrawal_reservations
			 WHERE withdrawal_id = ? AND status = 'active'
			 ORDER BY purpose FOR UPDATE
		`, candidate.WithdrawalID).Scan(&holds).Error; err != nil {
			return fmt.Errorf("lock the Solana withdrawal holds: %w", err)
		}
		if len(holds) == 0 {
			return ErrStateConflict
		}
		for _, hold := range holds {
			amountText := hold.Amount
			role := models.ProjectAssetPostingRolePrincipal
			switch hold.Purpose {
			case "network_fee":
				role = models.ProjectAssetPostingRoleNetworkFee
				// The fee the scanner recorded, which is what the validator
				// compares against.
				amountText = candidate.FeeText
			case "account_rent":
				// The held amount, not the transaction fee. Rent is not part of
				// chain_transactions.fee — a payer's native debit is fee plus
				// rent as one number and nothing separates them — so what proves
				// this posting is the immutable intent that recorded the funding,
				// which migration 59 joins to the transaction that landed.
				role = models.ProjectAssetPostingRoleRent
			}
			// A failed inclusion posts the fee and NOTHING else. See
			// releaseUnspentHold for why each of the other two is released.
			if !candidate.Succeeded && hold.Purpose != "network_fee" {
				if err := releaseUnspentHold(tx, hold.ID, hold.Purpose, owner, now); err != nil {
					return err
				}
				continue
			}
			amount, err := ledger.ParseExactAmount(amountText)
			if err != nil || amount.IsZero() {
				return fmt.Errorf("invalid settled Solana %s amount %q", hold.Purpose, amountText)
			}
			postingID := uuid.New()
			posting := models.ProjectAssetPosting{
				ID: postingID, ProjectAssetAccountID: hold.ProjectAssetAccountID,
				ProjectID: candidate.ProjectID, BlockchainID: candidate.BlockchainID,
				ChainAssetID: hold.ChainAssetID,
				Direction:    models.ProjectAssetPostingDirectionDebit,
				Amount:       amount, RawAmount: amount.String(),
				Role: role, SourceType: models.ProjectAssetPostingSourceWithdrawalSettlement,
				WithdrawalID: &candidate.WithdrawalID, CreatedBy: owner,
				EffectiveAt: now, CreatedAt: now,
			}
			if err := tx.Omit(clause.Associations).Create(&posting).Error; err != nil {
				return fmt.Errorf("append the Solana %s posting: %w", hold.Purpose, err)
			}
			consumed := tx.Exec(`
				UPDATE withdrawal_reservations
				   SET status = 'consumed', settlement_posting_id = ?,
				       terminal_at = ?, updated_at = ?
				 WHERE id = ? AND status = 'active'
			`, postingID, now, now, hold.ID)
			if consumed.Error != nil {
				return fmt.Errorf("consume the Solana %s hold: %w", hold.Purpose, consumed.Error)
			}
			if consumed.RowsAffected != 1 {
				return ErrStateConflict
			}
		}

		if err := finishWithdrawal(tx, candidate, now); err != nil {
			return err
		}
		return appendTerminalEvent(tx, candidate, now)
	})
}

// releaseUnspentHold gives back money the failed transaction never spent.
//
// # The principal
//
// It never left the treasury. Debiting the customer for it would charge them in
// full for a transfer that delivered nothing, and `confirmed` is terminal so
// nothing downstream could undo it. Migration 45 is the referee rather than a
// second opinion — its principal branch requires withdrawal_status =
// 'confirmed', so a principal posting on this path is refused at COMMIT whatever
// this function intends.
//
// # The account rent, which is the part unique to this chain
//
// A Solana transaction that fails is charged its fee and then ROLLED BACK in
// full: every instruction it carried is reverted, including the idempotent
// create that would have funded the destination's token account. So no account
// was opened and no rent was paid, and the treasury still holds those lamports.
// Migration 59 says the same thing independently — its rent branch demands a
// confirmed, successful withdrawal — so a rent posting here is refused too.
//
// The fee is the one hold that is NOT released: a failed Solana transaction
// still burns its signature fee, the canonical solana_transaction_fee effect
// proves it on the signer's own address, and that effect is not one canonical
// ingestion materialises into a project posting — it sits on the treasury signer
// rather than a deposit wallet or a sweep link — so this settlement is the only
// posting the fee ever gets.
func releaseUnspentHold(
	tx *gorm.DB, holdID uuid.UUID, purpose, owner string, now time.Time,
) error {
	released := tx.Exec(`
		UPDATE withdrawal_reservations
		   SET status = 'released', release_reason_code = ?, released_by = ?,
		       terminal_at = ?, updated_at = ?
		 WHERE id = ? AND status = 'active' AND purpose = ?
	`, protocolExecutionFailed, owner, now, now, holdID, purpose)
	if released.Error != nil {
		return fmt.Errorf("release the failed Solana %s hold: %w", purpose, released.Error)
	}
	if released.RowsAffected != 1 {
		return ErrStateConflict
	}
	return nil
}

// finishWithdrawal takes the withdrawal to the terminal state the RECEIPT says
// it reached.
//
// # Why `succeeded IS NOT NULL` was not enough
//
// The claim predicate only asks that the scanner reached a verdict. FALSE is a
// verdict, and on Solana it means a transaction that was included in a block,
// charged its fee, and had every one of its instructions rolled back. Migration
// 59 already refused to call that `confirmed`, so the money was never
// mis-posted — but the refusal arrived as a constraint violation that rolled the
// whole settlement back, leaving the withdrawal claimable, its holds active, and
// the task erroring on every cycle forever.
//
// # Why a failure is not retried
//
// `failed` is terminal and the lifecycle trigger refuses to move it, which is
// the point rather than a limitation. A Solana transfer that fails on chain
// usually cannot succeed on a retry either — a frozen destination account, a
// balance the treasury does not have, a mint that refuses the transfer — so
// re-signing would burn a second fee to reach the same result. The principal and
// the rent are released instead, so the money is spendable again and an operator
// may raise a fresh withdrawal command knowing why the first did not land.
func finishWithdrawal(tx *gorm.DB, candidate settlementCandidate, now time.Time) error {
	statement := `
		UPDATE withdrawals
		   SET status = 'confirmed', completed_at = ?, updated_at = ?
		 WHERE id = ? AND status = 'confirming'
	`
	arguments := []any{now, now, candidate.WithdrawalID}
	if !candidate.Succeeded {
		statement = `
			UPDATE withdrawals
			   SET status = 'failed', failure_code = ?, failure_message = ?,
			       failure_retryable = FALSE, completed_at = ?, updated_at = ?
			 WHERE id = ? AND status = 'confirming'
		`
		arguments = []any{
			protocolExecutionFailed,
			"the Solana transaction was included but its execution failed",
			now, now, candidate.WithdrawalID,
		}
	}
	result := tx.Exec(statement, arguments...)
	if result.Error != nil {
		return fmt.Errorf("finish the Solana withdrawal: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrStateConflict
	}
	return nil
}

// appendTerminalEvent publishes the outcome in the same transaction that decided
// it, which is what makes the outbox an outbox: there is no window in which the
// withdrawal is terminal and nobody has been told.
//
// Both outcomes emit. A lane that announced only its successes would leave a
// failed withdrawal looking exactly like one still in flight, and this failure is
// terminal — nothing later will produce the event instead.
func appendTerminalEvent(tx *gorm.DB, candidate settlementCandidate, now time.Time) error {
	status := "confirmed"
	if !candidate.Succeeded {
		status = "failed"
	}
	payload, err := json.Marshal(map[string]string{
		"withdrawal_id":  candidate.WithdrawalID.String(),
		"network_id":     candidate.BlockchainID.String(),
		"asset_id":       candidate.ChainAssetID.String(),
		"transaction_id": candidate.TransactionID.String(),
		"tx_hash":        candidate.TxHash,
		"status":         status,
	})
	if err != nil {
		return errors.New("encode the safe Solana withdrawal settlement event")
	}
	eventType := "withdrawal." + status
	event := models.OutboxEvent{
		ID: uuid.New(), ProjectID: &candidate.ProjectID,
		DeduplicationKey: "withdrawal:" + candidate.WithdrawalID.String() + ":" + eventType,
		EventType:        eventType, AggregateType: "withdrawal",
		AggregateID:   candidate.WithdrawalID.String(),
		SchemaVersion: 1, Payload: datatypes.JSON(payload),
		OccurredAt: now, AvailableAt: now, CreatedAt: now,
	}
	if err := tx.Omit(clause.Associations).Create(&event).Error; err != nil {
		return fmt.Errorf("append the Solana withdrawal %s event: %w", status, err)
	}
	return nil
}
