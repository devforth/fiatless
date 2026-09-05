package solanaoutbound

import (
	"context"
	"errors"
	"fmt"
	"time"

	"fiatless/internal/outbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Broadcast submits the exact encoded transaction and records what the cluster
// said. Unlike XRPL and Bitcoin, a failed send does not requeue: a retry takes
// a fresh blockhash and is a second includable transaction, so the withdrawal
// stays in `signing` until RecoverExpired proves the first can no longer land.
func (s *Store) Broadcast(
	ctx context.Context,
	prepared PreparedTransaction,
	send func(context.Context, string) (SendOutcome, string, error),
) (SendOutcome, error) {
	if s == nil || s.lane == nil || send == nil {
		return "", ErrInvalidStore
	}
	return s.lane.Broadcast(ctx, prepared.Prepared, outbound.HoldInSigning, 0,
		func(ctx context.Context, _ []byte) (SendOutcome, string, error) {
			return send(ctx, prepared.EncodedTransaction())
		})
}

// IngestionHorizon is how far canonical ingestion has progressed, in both of
// Solana's counters: Slot is the scanner's watermark, BlockHeight is that
// block's height read from the node (see NodeRPC.BlockHeightAt).
type IngestionHorizon struct {
	Slot        uint64
	BlockHeight uint64
}

// IngestedSlot is the newest slot canonical ingestion has committed a block
// for: the checkpoint's own last block, not next_position - 1, because a
// skipped slot advances next_position without producing a block.
func (s *Store) IngestedSlot(ctx context.Context, networkIDs []uuid.UUID) (uint64, error) {
	if s == nil || s.db == nil || ctx == nil || len(networkIDs) == 0 {
		return 0, ErrInvalidStore
	}
	var watermark struct {
		Position uint64 `gorm:"column:position"`
		Streams  int64  `gorm:"column:streams"`
	}
	// One healthy stream per network; the count stops the others' progress
	// from standing in for a missing one.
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

// AdoptLanded moves a withdrawal whose signed transaction is on chain out of
// `signing` into the settling path, keyed on the exact hash that landed; a
// timeout must never resolve a question the chain has answered. The signing
// lease need not have expired: an ambiguous send leaves it running past the
// blockhash window.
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

// RecoverExpired resolves one withdrawal whose signed transaction has aged out
// and never reached the chain: holds released, then re-signed or, with no
// attempts left, closed. The proof needs three facts: the cluster's height is
// past last_valid_block_height, no canonical transaction carries the hash, and
// ingestion has read past that height. The third makes the second mean
// anything; a scanner that is merely behind is silent for the same reason an
// unincluded transaction is. A `signing` row requeues; any exhausted row
// fails; a `broadcast` row (accepted send, then dropped) with attempts left
// stays parked, holds intact, because the lifecycle trigger admits
// broadcast -> queued only via xrpl_signed_send_is_provably_absent.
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
			Exhausted    bool      `gorm:"column:exhausted"`
		}
		result := tx.Raw(`
			SELECT withdrawal.id AS withdrawal_id, withdrawal.lease_fencing_token,
			       (withdrawal.attempt_count >= withdrawal.max_attempts) AS exhausted
			  FROM withdrawals AS withdrawal
			 WHERE withdrawal.blockchain_id IN ?
			   AND withdrawal.status IN ('signing', 'broadcast', 'queued')
			   -- Something was signed. A claim that died before it produced an
			   -- intent is ReleaseClaim's, not a proof about intents.
			   AND EXISTS (
			       SELECT 1 FROM solana_transaction_intents AS intent
			        WHERE intent.withdrawal_id = withdrawal.id
			          AND intent.blockchain_id = withdrawal.blockchain_id
			   )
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
			   -- and an ending the schema admits today; see the note above.
			   AND (withdrawal.status = 'signing' OR
			        withdrawal.attempt_count >= withdrawal.max_attempts)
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
		if candidate.Exhausted {
			return outbound.FailExhausted(tx, candidate.WithdrawalID, candidate.Fence, owner)
		}
		if err := outbound.ReleaseHolds(
			tx, candidate.WithdrawalID, owner, "blockhash_expired_without_inclusion"); err != nil {
			return err
		}
		return outbound.RequeueSigning(
			tx, candidate.WithdrawalID, candidate.Fence, retryDelay,
			"blockhash_expired_without_inclusion")
	})
}

// SettleNext posts the ledger side of one settled Solana withdrawal. A failed
// Solana transaction was included, burned its fee, and rolled back every
// instruction including the idempotent create, so only the fee posts; the
// principal and any rent are released and the withdrawal fails terminally.
func (s *Store) SettleNext(ctx context.Context, owner string) error {
	if s == nil || s.lane == nil {
		return ErrInvalidStore
	}
	err := s.lane.SettleNext(ctx, owner,
		"the Solana transaction was included but its execution failed")
	if errors.Is(err, outbound.ErrNothingToSettle) {
		return ErrStillLive
	}
	return err
}
