package solanaoutbound

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"

	"github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A failed send is held in `signing`, not requeued: a retry would be a second includable transaction.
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
			outcome, reference, err := send(ctx, prepared.EncodedTransaction())
			// "Already processed" names no signature: the cluster holds these very bytes.
			if outcome == SendAccepted && reference == "" {
				reference = prepared.TxHash
			}
			return outcome, reference, err
		})
}

type IngestionHorizon struct {
	Slot        uint64
	BlockHeight uint64
}

// Back-pressure, not a fault: it clears once the scanner holds a healthy block with a height, read moments ago.
var ErrBlockhashUnscanned = errors.New("the Solana scanner holds no healthy block with a height, read in the last " +
	"15 s, to sign under")

// The scanner's newest block, never the node's blockhash or height: a node that understates the expiry would get
// the payout signed again while its first transaction can still land.
func ScannedWindow(ctx context.Context, db *gorm.DB, networkID uuid.UUID) (BlockhashWindow, error) {
	if db == nil || ctx == nil {
		return BlockhashWindow{}, ErrInvalidStore
	}
	var newest struct {
		Hash   string `gorm:"column:block_hash"`
		Height *int64 `gorm:"column:block_height"`
	}
	result := db.WithContext(ctx).Raw(`
		SELECT block.block_hash, (block.metadata->>'block_height')::bigint AS block_height
		  FROM chain_sync_checkpoints AS checkpoint
		  JOIN chain_blocks AS block
		    ON block.id = checkpoint.last_block_id
		   AND block.blockchain_id = checkpoint.blockchain_id
		   AND block.status = 'canonical'
		 WHERE checkpoint.blockchain_id = ?
		   AND checkpoint.stream = 'live:solana:canonical:v1'
		   AND checkpoint.scanner_stale IS FALSE
		   AND checkpoint.halted_at IS NULL
		   AND checkpoint.last_error IS NULL
		   -- A finalized blockhash already spent about 32 of its 151 blocks; an older scan (a restart, a long read)
		   -- may name one the cluster no longer takes, and its send would spend an attempt on a refusal.
		   AND checkpoint.last_successful_scan_at > clock_timestamp() - interval '15 seconds'
	`, networkID).Scan(&newest)
	if result.Error != nil {
		return BlockhashWindow{}, fmt.Errorf("read the Solana scanner's newest block: %w", result.Error)
	}
	blockhash, err := solana.HashFromBase58(newest.Hash)
	if result.RowsAffected != 1 || newest.Height == nil || *newest.Height <= 0 || err != nil {
		return BlockhashWindow{}, ErrBlockhashUnscanned
	}
	height := uint64(*newest.Height)
	return BlockhashWindow{
		Blockhash: blockhash.String(), CurrentHeight: height,
		LastValidBlockHeight: height + maxBlockhashWindow,
	}, nil
}

// The checkpoint's last block, not next_position - 1: a skipped slot advances next_position without a block. Its height
// is the one the scanner stored, never the node's word.
func (s *Store) scannedHorizon(ctx context.Context, networkIDs []uuid.UUID) (IngestionHorizon, error) {
	if s == nil || s.db == nil || ctx == nil || len(networkIDs) == 0 {
		return IngestionHorizon{}, ErrInvalidStore
	}
	var watermark struct {
		Position uint64 `gorm:"column:position"`
		Height   uint64 `gorm:"column:height"`
		Streams  int64  `gorm:"column:streams"`
	}
	// The count stops other networks' progress from standing in for a missing stream or height.
	result := s.db.WithContext(ctx).Raw(`
		SELECT COALESCE(min(block.position), 0) AS position,
		       COALESCE(min((block.metadata->>'block_height')::bigint), 0) AS height,
		       count(block.metadata->>'block_height') AS streams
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
		return IngestionHorizon{}, fmt.Errorf("read the Solana ingestion watermark: %w", result.Error)
	}
	if watermark.Streams != int64(len(networkIDs)) || watermark.Height == 0 {
		return IngestionHorizon{}, ErrStillLive
	}
	return IngestionHorizon{Slot: watermark.Position, BlockHeight: watermark.Height}, nil
}

// The lease need not have expired: an ambiguous send leaves it running past the blockhash window.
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
		// The same write an accepted send performs: nothing may re-sign a landed transaction.
		return s.lane.MarkBroadcast(tx, candidate.WithdrawalID, candidate.Fence, candidate.TxHash)
	})
}

// Absence proves nothing until a healthy ingestion has read past the expiry height; the horizon is
// measured on the same checkpoint block solana_signed_send_is_provably_absent reads.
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
			       `+sqlfrag.WithdrawalExhausted+` AS exhausted
			  FROM withdrawals AS withdrawal
			 WHERE withdrawal.blockchain_id IN ?
			   AND withdrawal.status IN ('signing', 'broadcast', 'queued')
			   -- Something was signed. A claim that died before it produced an
			   -- intent is RequeueStrandedClaims', not a proof about intents.
			   -- A signing row needs its own fence's intent: a re-sign committed after this snapshot is never released.
			   AND EXISTS (
			       SELECT 1 FROM signed_transaction_intents AS intent
			        WHERE intent.withdrawal_id = withdrawal.id
			          AND intent.blockchain_id = withdrawal.blockchain_id
			          AND intent.protocol = 'solana'
			          AND (withdrawal.status <> 'signing' OR
			               intent.withdrawal_fencing_token = withdrawal.lease_fencing_token)
			   )
			   -- (1) every intent for this withdrawal has aged out. ALL, not any:
			   -- one still-valid blockhash means a transaction that can still land.
			   AND NOT EXISTS (
			       SELECT 1 FROM signed_transaction_intents AS live
			        WHERE live.withdrawal_id = withdrawal.id
			          AND live.solana_last_valid_block_height >= ?
			   )
			   -- (2) nothing on chain carries any of their hashes. A reverted
			   -- transaction is one a reorg dropped, and with the window closed
			   -- it can never be included again.
			   AND NOT EXISTS (
			       SELECT 1
			         FROM signed_transaction_intents AS signed
			         JOIN chain_transactions AS transaction
			           ON transaction.blockchain_id = signed.blockchain_id
			          AND transaction.tx_hash = signed.tx_hash
			          AND transaction.state <> 'reverted'
			        WHERE signed.withdrawal_id = withdrawal.id
			          AND signed.protocol = 'solana'
			   )
			   -- (3) and ingestion has actually READ every block those hashes
			   -- could have appeared in, the one past the expiry included: the
			   -- cluster still takes the transaction there.
			   AND NOT EXISTS (
			       SELECT 1 FROM signed_transaction_intents AS unread
			        WHERE unread.withdrawal_id = withdrawal.id
			          AND unread.solana_last_valid_block_height >= ?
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
			   -- The schema's proof: its trigger checks broadcast -> queued, never signing -> queued.
			   AND solana_signed_send_is_provably_absent(withdrawal.id, withdrawal.blockchain_id)
			   -- A queued row is left to its own lane unless it has no attempts
			   -- left: requeueing an already queued row every cycle is a busy
			   -- loop, not a recovery.
			   AND (withdrawal.status <> 'queued' OR `+sqlfrag.WithdrawalExhausted+`)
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
			tx, candidate.WithdrawalID, candidate.Fence, retryDelay, owner,
			"blockhash_expired_without_inclusion")
	})
}

// A failed transaction still burned its fee and rolled back the create, so only the fee posts.
func (s *Store) SettleNext(ctx context.Context, owner string) error {
	if s == nil || s.lane == nil {
		return ErrInvalidStore
	}
	// A payout says confirming from its inclusion until it settles at the depth (owner default 12-02, as Tron's).
	if err := s.lane.LinkIncluded(ctx); err != nil {
		return err
	}
	err := s.lane.SettleNext(ctx, owner,
		"the Solana transaction was included but its execution failed")
	if errors.Is(err, outbound.ErrNothingToSettle) {
		return ErrStillLive
	}
	return err
}
