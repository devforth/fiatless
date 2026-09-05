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
	if s == nil || s.lane == nil || send == nil {
		return "", ErrInvalidStore
	}
	return s.lane.Broadcast(ctx, prepared.Prepared, outbound.HoldInSigning, 0,
		func(ctx context.Context, _ []byte) (SendOutcome, string, error) {
			return send(ctx, prepared.EncodedTransaction())
		})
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

// RecoverExpired resolves one withdrawal whose signed transaction has aged out
// and never reached the chain: its holds are released, and it is signed again
// or, with no attempts left, closed.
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
//
// # Which rows, and which ending
//
// A `signing` row is what a rejected or unanswered send leaves behind. A
// `broadcast` row is an ACCEPTED send the cluster then dropped: the RPC node
// forwarded it, congestion kept it out of every block, and its blockhash aged
// out — and nothing else ever looked at it again, because settlement needs a
// confirmed chain transaction and Claim reads only `queued`. The principal, the
// fee and any rent stayed held forever. A `queued` row is looked at only once
// its attempts are spent: the generic reaper refuses every withdrawal with a
// signed intent, so an exhausted row whose last episode was recovered back to
// the queue would otherwise sit there, terminal to nobody.
//
//	requeue  a `signing` row with attempts left; the schema admits it.
//	fail     any row with no attempts left. Terminal, holds released.
//	park     a `broadcast` row with attempts left. The lifecycle trigger admits
//	         broadcast -> queued only on the XRPL absence proof, so this proven
//	         non-send is not offered the transition — it would be refused on
//	         every cycle — and stays parked, holds intact, until the schema
//	         learns the Solana proof. The refusal is pinned by
//	         TestADroppedSolanaSendWithAttemptsLeftIsParkedUntilTheSchemaAdmitsTheRequeue.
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

// SettleNext posts the ledger side of one settled Solana withdrawal.
//
// A Solana transaction that FAILS was included in a block, burned its signature
// fee, and had every instruction rolled back — including the idempotent create
// that would have funded the destination's token account. So the fee posts and
// nothing else: the principal and any rent are released, because the treasury
// still holds those lamports, and the withdrawal is failed terminally, because
// a transfer that fails on chain usually cannot succeed on a retry either.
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
