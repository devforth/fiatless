package tronoutbound

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"fiatless/internal/applog"
	chaintron "fiatless/internal/chainsync/tron"
	"fiatless/internal/outbound"
	"fiatless/internal/sqlfrag"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Ambiguous is not a failure: on Tron an unknown outcome becomes knowable once expiration passes.
type SendOutcome = outbound.SendOutcome

const (
	SendAccepted  = outbound.SendAccepted
	SendRejected  = outbound.SendRejected
	SendAmbiguous = outbound.SendAmbiguous
)

// A send error is ambiguous; an unaccepted send stays in `signing` until the expiry proof frees it.
func (s *Store) Broadcast(
	ctx context.Context,
	prepared PreparedTransaction,
	send func(context.Context, []byte) (SendOutcome, string, error),
) (SendOutcome, error) {
	if s == nil || s.lane == nil || send == nil {
		return "", ErrInvalidStore
	}
	return s.lane.Broadcast(ctx, prepared.Prepared, outbound.HoldInSigning, 0,
		func(ctx context.Context, wire []byte) (SendOutcome, string, error) {
			outcome, providerReference, err := send(ctx, wire)
			if err != nil {
				outcome = SendAmbiguous
			}
			return outcome, providerReference, err
		})
}

type AdoptedTransaction struct {
	WithdrawalID              uuid.UUID
	SignedTransactionIntentID uuid.UUID
	TxHash                    string
}

// Without this a propagated ambiguous send sits in `signing`: settlement reads only broadcast and confirming.
// A reverted transaction is not adopted: the intent guard treats it as never landed and admits a re-sign.
func (s *Store) AdoptLandedTransaction(
	ctx context.Context,
	networkIDs []uuid.UUID,
) (AdoptedTransaction, error) {
	if s == nil || s.db == nil || ctx == nil || len(networkIDs) == 0 {
		return AdoptedTransaction{}, ErrInvalidStore
	}

	var adopted AdoptedTransaction
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row struct {
			WithdrawalID uuid.UUID `gorm:"column:withdrawal_id"`
			IntentID     uuid.UUID `gorm:"column:intent_id"`
			TxHash       string    `gorm:"column:tx_hash"`
			Fence        int64     `gorm:"column:lease_fencing_token"`
		}
		result := tx.Raw(`
			SELECT tron_intent.withdrawal_id,
			       tron_intent.signed_transaction_intent_id AS intent_id,
			       intent.tx_hash,
			       withdrawal.lease_fencing_token
			  FROM tron_transaction_intents AS tron_intent
			  JOIN signed_transaction_intents AS intent
			    ON intent.id = tron_intent.signed_transaction_intent_id
			  JOIN withdrawals AS withdrawal
			    ON withdrawal.id = tron_intent.withdrawal_id
			 WHERE withdrawal.status = 'signing'
			   AND withdrawal.blockchain_id IN ?`+s.ownKinds("withdrawal")+`
			   AND intent.withdrawal_fencing_token = withdrawal.lease_fencing_token
			   AND NOT EXISTS (
			       SELECT 1
			         FROM outbound_broadcast_attempts AS attempt
			        WHERE attempt.signed_transaction_intent_id = intent.id
			          AND attempt.status = 'started'
			          -- An attempt is only in flight while a worker is still
			          -- there to finish it. A process that died between
			          -- PrepareSignedTransaction and Broadcast leaves this row
			          -- open forever, and nothing else ever closes it — so
			          -- without the lease check both endings were blocked and
			          -- the withdrawal was stranded by a corpse.
			          AND withdrawal.lease_expires_at > clock_timestamp()
			   )
			   AND EXISTS (
			       SELECT 1
			         FROM chain_transactions AS landed
			        WHERE landed.blockchain_id = intent.blockchain_id
			          AND landed.tx_hash = intent.tx_hash
			          AND landed.state <> 'reverted'
			   )
			 ORDER BY tron_intent.expiration
			 LIMIT 1
			 FOR UPDATE OF withdrawal
		`, networkIDs).Scan(&row)
		if result.Error != nil {
			return fmt.Errorf("load landed Tron transaction: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrNothingLanded
		}

		// The same write an accepted send performs: nothing may re-sign a landed transaction.
		if err := s.lane.MarkBroadcast(tx, row.WithdrawalID, row.Fence, row.TxHash); err != nil {
			return err
		}

		adopted = AdoptedTransaction{
			WithdrawalID: row.WithdrawalID, SignedTransactionIntentID: row.IntentID,
			TxHash: row.TxHash,
		}
		return nil
	})
	if err != nil {
		return AdoptedTransaction{}, err
	}
	return adopted, nil
}

type DeadTransaction struct {
	WithdrawalID              uuid.UUID
	SignedTransactionIntentID uuid.UUID
	TxHash                    string
	Expiration                time.Time
}

// The expiration is in the signed bytes, so no later block can include the transaction. The clock is the
// newest canonical block's, so a scanner that has not read past it yet answers ErrStillLive, and so does a witness
// that does not confirm the send absent.
func (s *Store) ResolveExpiredTransaction(
	ctx context.Context,
	lease Lease,
	retryDelay time.Duration,
	witness AbsenceWitness,
) (DeadTransaction, error) {
	return s.resolveDead(ctx, &lease, nil, retryDelay, witness)
}

// Needs no lease: protect_withdrawal_lease_fence pins it in signing; replicas serialize on the row lock.
func (s *Store) RecoverNext(
	ctx context.Context,
	owner string,
	networkIDs []uuid.UUID,
	retryDelay time.Duration,
	witness AbsenceWitness,
) (DeadTransaction, error) {
	if owner == "" || len(networkIDs) == 0 {
		return DeadTransaction{}, ErrInvalidStore
	}
	return s.resolveDead(ctx, nil, &recoveryScope{owner: owner, networkIDs: networkIDs}, retryDelay, witness)
}

// owner is recorded as the releaser, not authorised against.
type recoveryScope struct {
	owner      string
	networkIDs []uuid.UUID
}

// The most expired payouts one pass asks the witness about, so one it holds does not stall the rest.
const deadCandidateLimit = 8

// signing: rejected or unanswered; broadcast: accepted but dropped; queued: only once exhausted (the generic reaper
// skips signed rows). The trigger runs the same proof for broadcast -> queued.
func deadSource(selector string) string {
	return `
		  FROM tron_transaction_intents AS tron_intent
		  JOIN signed_transaction_intents AS intent
		    ON intent.id = tron_intent.signed_transaction_intent_id
		  JOIN withdrawals AS withdrawal
		    ON withdrawal.id = tron_intent.withdrawal_id
		 WHERE withdrawal.status IN ('signing', 'broadcast', 'queued')` + selector + `
		   AND (withdrawal.status <> 'queued' OR ` + sqlfrag.WithdrawalExhausted + `)
		   -- The holds are its fence's: a re-claim that has not signed yet has none, and is RequeueStrandedClaims'.
		   AND (withdrawal.status = 'queued' OR
		        intent.withdrawal_fencing_token = withdrawal.lease_fencing_token)
		   AND tron_signed_send_is_provably_absent(withdrawal.id, withdrawal.blockchain_id)
		   AND NOT EXISTS (
		       SELECT 1
		         FROM outbound_broadcast_attempts AS attempt
		        WHERE attempt.signed_transaction_intent_id = intent.id
		          AND attempt.status = 'started'
		          -- An attempt is only in flight while a worker is still
		          -- there to finish it. A process that died between
		          -- PrepareSignedTransaction and Broadcast leaves this row
		          -- open forever, and nothing else ever closes it — so
		          -- without the lease check both endings were blocked and
		          -- the withdrawal was stranded by a corpse.
		          AND withdrawal.lease_expires_at > clock_timestamp()
		   )`
}

// Every send the proof's landing clause reads, and the block its time clause stands on (tron_chain_time_has_passed).
var deadWitnessed = `
		       (SELECT string_agg(signed.tx_hash, ',' ORDER BY signed.tx_hash)
		          FROM signed_transaction_intents AS signed
		         WHERE signed.withdrawal_id = withdrawal.id
		           AND signed.blockchain_id = withdrawal.blockchain_id
		           AND signed.protocol = 'tron') AS tx_hashes,
		       (SELECT buried.position
		          FROM chain_sync_checkpoints AS checkpoint
		          JOIN chain_blocks AS tip
		            ON tip.id = checkpoint.last_block_id
		           AND tip.blockchain_id = checkpoint.blockchain_id
		           AND tip.status = 'canonical'
		          JOIN LATERAL (
		              SELECT proof.position
		                FROM chain_blocks AS proof
		               WHERE proof.blockchain_id = checkpoint.blockchain_id
		                 AND proof.status = 'canonical'
		                 AND proof.position <= tip.position - ` + absenceProofDepth + `
		               ORDER BY proof.position DESC
		               LIMIT 1
		          ) AS buried ON true
		         WHERE checkpoint.blockchain_id = withdrawal.blockchain_id
		           AND checkpoint.stream = '` + chaintron.Stream + `') AS proof_block`

var absenceProofDepth = strconv.Itoa(chaintron.AbsenceProofDepth)

type deadCandidate struct {
	WithdrawalID uuid.UUID `gorm:"column:withdrawal_id"`
	TxHashes     string    `gorm:"column:tx_hashes"`
	ProofBlock   *int64    `gorm:"column:proof_block"`
}

func (s *Store) resolveDead(
	ctx context.Context,
	lease *Lease,
	scope *recoveryScope,
	retryDelay time.Duration,
	witness AbsenceWitness,
) (DeadTransaction, error) {
	if s == nil || s.db == nil || ctx == nil || retryDelay < 0 || witness == nil ||
		(lease == nil) == (scope == nil) {
		return DeadTransaction{}, ErrInvalidStore
	}

	var (
		selector  string
		arguments []any
		actor     string
	)
	if scope != nil {
		selector = `
		   AND withdrawal.blockchain_id IN ?`
		arguments = []any{scope.networkIDs}
		actor = scope.owner
	} else {
		selector = `
		   AND withdrawal.id = ?
		   AND withdrawal.lease_owner = ?
		   AND withdrawal.lease_fencing_token = ?`
		arguments = []any{lease.WithdrawalID, lease.Owner, lease.FencingToken}
		actor = lease.Owner
	}
	selector += s.ownKinds("withdrawal")

	// Asked before the transaction that ends the payout, both endings alike: the witness is a network read.
	var candidates []deadCandidate
	if err := s.db.WithContext(ctx).Raw(`
		SELECT withdrawal_id, tx_hashes, proof_block
		  FROM (SELECT DISTINCT ON (withdrawal.id) withdrawal.id AS withdrawal_id, tron_intent.expiration,
		               `+deadWitnessed+deadSource(selector)+`
		         ORDER BY withdrawal.id, tron_intent.expiration DESC) AS candidate
		 ORDER BY expiration DESC
		 LIMIT ?
	`, append(arguments, deadCandidateLimit)...).Scan(&candidates).Error; err != nil {
		return DeadTransaction{}, fmt.Errorf("load expired Tron transactions: %w", err)
	}
	var held error
	for _, candidate := range candidates {
		if candidate.ProofBlock == nil || candidate.TxHashes == "" {
			continue
		}
		if err := witness.ConfirmAbsent(ctx, *candidate.ProofBlock, strings.Split(candidate.TxHashes, ",")); err != nil {
			nameHeldAbsence(candidate.WithdrawalID, err)
			held = errors.Join(held, err)
			continue
		}
		dead, err := s.endDead(ctx, selector, append(arguments, candidate.WithdrawalID), candidate, actor, retryDelay)
		if errors.Is(err, ErrStillLive) {
			continue
		}
		return dead, err
	}
	if held != nil {
		return DeadTransaction{}, errors.Join(ErrStillLive, held)
	}
	return DeadTransaction{}, ErrStillLive
}

// The payout and its holds stay: Tronscan behind or silent is a wait, a send it holds is the operator's to read.
func nameHeldAbsence(withdrawalID uuid.UUID, reason error) {
	if errors.Is(reason, ErrTronscanHoldsTheSend) {
		applog.L().Warn("an expired Tron payout the node's blocks show absent is held by Tronscan: it may have paid, "+
			"so it is not signed again and its holds stay; check that TRON_NODE_ADDRESS serves full blocks "+
			"(docs/runbooks/lane-backlog-alerts.md)", "withdrawal_id", withdrawalID, "reason", reason)
		return
	}
	applog.L().Info("an expired Tron payout waits for Tronscan to show its send absent before it is signed again",
		"withdrawal_id", withdrawalID, "reason", reason)
}

// The witnessed candidate under its lock, with the same sends: one signed since it was asked is not witnessed.
func (s *Store) endDead(
	ctx context.Context,
	selector string,
	arguments []any,
	witnessed deadCandidate,
	actor string,
	retryDelay time.Duration,
) (DeadTransaction, error) {
	var dead DeadTransaction
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row struct {
			WithdrawalID uuid.UUID `gorm:"column:withdrawal_id"`
			IntentID     uuid.UUID `gorm:"column:intent_id"`
			TxHash       string    `gorm:"column:tx_hash"`
			Expiration   time.Time `gorm:"column:expiration"`
			Fence        int64     `gorm:"column:lease_fencing_token"`
			Exhausted    bool      `gorm:"column:exhausted"`
			TxHashes     string    `gorm:"column:tx_hashes"`
		}
		result := tx.Raw(`
			SELECT tron_intent.withdrawal_id,
			       tron_intent.signed_transaction_intent_id AS intent_id,
			       intent.tx_hash,
			       tron_intent.expiration,
			       withdrawal.lease_fencing_token,
			       `+sqlfrag.WithdrawalExhausted+` AS exhausted,
			       `+deadWitnessed+deadSource(selector+`
			   AND withdrawal.id = ?`)+`
			 ORDER BY tron_intent.expiration DESC
			 LIMIT 1
			 FOR UPDATE OF withdrawal
		`, arguments...).Scan(&row)
		if result.Error != nil {
			return fmt.Errorf("load expired Tron transaction: %w", result.Error)
		}
		if result.RowsAffected != 1 || row.TxHashes != witnessed.TxHashes {
			return ErrStillLive
		}
		dead = DeadTransaction{
			WithdrawalID: row.WithdrawalID, SignedTransactionIntentID: row.IntentID,
			TxHash: row.TxHash, Expiration: row.Expiration.UTC(),
		}
		// A dead worker's attempt stays open and the intent guard refuses a re-sign behind it; the proof says it cannot land.
		if err := tx.Exec(`
			UPDATE outbound_broadcast_attempts
			   SET status = 'ambiguous', safe_error_code = 'send_outcome_unrecorded',
			       completed_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE withdrawal_id = ? AND status = 'started'
		`, row.WithdrawalID).Error; err != nil {
			return fmt.Errorf("close the Tron broadcast attempts no worker finished: %w", err)
		}
		if row.Exhausted {
			return outbound.FailExhausted(tx, row.WithdrawalID, row.Fence, actor)
		}

		// Safe only on the proof above: the money never left.
		released := tx.Exec(`
			UPDATE withdrawal_reservations
			   SET status = 'released',
			       release_reason_code = 'expired_without_inclusion',
			       released_by = ?, terminal_at = clock_timestamp(),
			       updated_at = clock_timestamp()
			 WHERE withdrawal_id = ? AND status = 'active'
			   AND withdrawal_fencing_token = ?
		`, actor, row.WithdrawalID, row.Fence)
		if released.Error != nil {
			return fmt.Errorf("release expired Tron reservations: %w", released.Error)
		}
		if released.RowsAffected == 0 {
			return ErrStateConflict
		}
		return outbound.RequeueSigning(
			tx, row.WithdrawalID, row.Fence, retryDelay, actor, "expired_without_inclusion")
	})
	if err != nil {
		return DeadTransaction{}, err
	}
	return dead, nil
}
