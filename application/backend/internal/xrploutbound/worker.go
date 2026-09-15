package xrploutbound

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/outbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	ErrNothingToSettle = outbound.ErrNothingToSettle
	// ErrNothingToRecover covers both "nothing is stranded" and "stranded, but
	// nothing yet proves what happened to it".
	ErrNothingToRecover = errors.New("no stranded XRPL withdrawal can be resolved yet")
)

// Broadcast submits the exact signed blob and records what rippled said. Only a
// rejected send requeues: rippled has said the bytes can never apply and the
// sequence is unconsumed. An ambiguous send parks in `broadcast`, where
// settlement keys on the intent's hash if it lands and Recover frees it once
// the chain is ingested past the window without it; a re-sign would take a new
// sequence and both could validate.
func (s *Store) Broadcast(
	ctx context.Context,
	prepared PreparedTransaction,
	retryDelay time.Duration,
	send func(context.Context, string) (SendOutcome, string, error),
) (SendOutcome, error) {
	if s == nil || s.lane == nil || send == nil {
		return "", ErrInvalidStore
	}
	return s.lane.Broadcast(ctx, prepared.Prepared, outbound.RequeueRejectedParkAmbiguous, retryDelay,
		func(ctx context.Context, _ []byte) (SendOutcome, string, error) {
			return send(ctx, prepared.SignedBlob())
		})
}

// strandedWithdrawal is one row the recovery lane may act on, with the evidence
// that decides which action.
type strandedWithdrawal struct {
	WithdrawalID uuid.UUID `gorm:"column:withdrawal_id"`
	Status       string    `gorm:"column:status"`
	Fence        int64     `gorm:"column:lease_fencing_token"`
	LandedHash   string    `gorm:"column:landed_hash"`
	Exhausted    bool      `gorm:"column:exhausted"`
}

// unsignedClaimCode marks a claim that never produced a signature and
// windowClosedCode a signature that never landed; an operator should not have
// to guess which crash they are looking at.
const (
	unsignedClaimCode = "signing_never_produced_a_transaction"
	windowClosedCode  = "ledger_window_closed_without_inclusion"
	exhaustedCode     = outbound.AttemptsExhaustedCode
)

// Recover resolves one withdrawal no other loop can finish: a claim that died
// before signing, a signing that died before recording its send, or a send
// whose outcome was never learned. It acts only on evidence from the canonical
// checkpoint this deployment ingested, never a node's validated index, which
// can be ahead of the scanner. A signed hash on the ingested chain adopts the
// row into `broadcast`, where settlement looks; nothing signed, or
// xrpl_signed_send_is_provably_absent, requeues (fails once attempts are
// exhausted); anything else stays parked. An expired lease only makes a
// `signing` row eligible, it justifies nothing.
func (s *Store) Recover(
	ctx context.Context, owner string, networkIDs []uuid.UUID, retryDelay time.Duration,
) error {
	if s == nil || s.db == nil || ctx == nil || owner == "" || len(networkIDs) == 0 {
		return ErrInvalidStore
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var candidate strandedWithdrawal
		result := tx.Raw(`
			SELECT withdrawal.id AS withdrawal_id, withdrawal.status,
			       withdrawal.lease_fencing_token,
			       COALESCE(landed.tx_hash, '') AS landed_hash,
			       (withdrawal.attempt_count >= withdrawal.max_attempts) AS exhausted
			  FROM withdrawals AS withdrawal
			  LEFT JOIN LATERAL (
			      SELECT chain.tx_hash
			        FROM signed_transaction_intents AS signed
			        JOIN chain_transactions AS chain
			          ON chain.blockchain_id = signed.blockchain_id
			         AND chain.tx_hash = signed.tx_hash
			         AND chain.state <> 'reverted'
			       WHERE signed.withdrawal_id = withdrawal.id
			         AND signed.blockchain_id = withdrawal.blockchain_id
			         AND signed.protocol = 'xrpl'
			       ORDER BY signed.signing_generation DESC
			       LIMIT 1
			  ) AS landed ON TRUE
			 WHERE withdrawal.blockchain_id IN @networks
			   AND withdrawal.status IN ('queued', 'signing', 'broadcast')
			   AND (withdrawal.status <> 'signing' OR
			        withdrawal.lease_expires_at < clock_timestamp())
			   AND (
			       -- exact evidence, for a row not already following it
			       (landed.tx_hash IS NOT NULL AND withdrawal.status <> 'broadcast')
			       -- a claim that died before it signed anything
			    OR (withdrawal.status = 'signing' AND NOT EXISTS (
			            SELECT 1
			              FROM xrpl_transaction_intents AS intent
			             WHERE intent.withdrawal_id = withdrawal.id
			               AND intent.blockchain_id = withdrawal.blockchain_id))
			       -- proven absence. A queued row is left to its own lane unless
			       -- it has no attempts left, because requeueing an already
			       -- queued row every cycle is a busy loop, not a recovery.
			    OR (xrpl_signed_send_is_provably_absent(
			            withdrawal.id, withdrawal.blockchain_id)
			        AND (withdrawal.status <> 'queued' OR
			             withdrawal.attempt_count >= withdrawal.max_attempts))
			   )
			 ORDER BY withdrawal.updated_at
			 LIMIT 1
			   FOR UPDATE OF withdrawal SKIP LOCKED
		`, map[string]any{"networks": networkIDs}).Scan(&candidate)
		if result.Error != nil {
			return fmt.Errorf("find a stranded XRPL withdrawal: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrNothingToRecover
		}
		if candidate.LandedHash != "" {
			return adoptLandedTransaction(tx, candidate)
		}
		if candidate.Exhausted {
			return outbound.FailExhausted(tx, candidate.WithdrawalID, candidate.Fence, owner)
		}
		return requeueStranded(tx, candidate, owner, retryDelay)
	})
}

// adoptLandedTransaction points a stranded withdrawal at the transaction this
// deployment ingested under one of its own signed hashes. It lands in
// `broadcast` so ordinary settlement claims it by hash. The lifecycle trigger
// admits queued -> broadcast only carrying such a hash, so a wrong query here
// is refused at the schema. next_attempt_at clears with the status
// (ck_withdrawals_queue); the attempt count is untouched because adopting
// evidence is not a delivery attempt.
func adoptLandedTransaction(tx *gorm.DB, candidate strandedWithdrawal) error {
	adopted := tx.Exec(`
		UPDATE withdrawals
		   SET status = 'broadcast', tx_hash = ?, broadcast_at = clock_timestamp(),
		       next_attempt_at = NULL,
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status IN ('queued', 'signing')
	`, candidate.LandedHash, candidate.WithdrawalID)
	if adopted.Error != nil {
		return fmt.Errorf("adopt the landed XRPL transaction: %w", adopted.Error)
	}
	if adopted.RowsAffected != 1 {
		return ErrStateConflict
	}
	return nil
}

// requeueStranded returns a withdrawal to the queue on proof that nothing it
// signed can pay anyone. A closed window alone is not that proof: it says the
// transaction cannot be included again, not that it never was. So the predicate
// is an absence, and the lifecycle trigger enforces the same one for
// broadcast -> queued.
func requeueStranded(
	tx *gorm.DB, candidate strandedWithdrawal, owner string, retryDelay time.Duration,
) error {
	reason := windowClosedCode
	if candidate.Status == "signing" {
		// Only distinguishable here; once requeued, the evidence of which crash
		// it was is gone.
		var signed int64
		if err := tx.Raw(`
			SELECT count(*) FROM xrpl_transaction_intents WHERE withdrawal_id = ?
		`, candidate.WithdrawalID).Scan(&signed).Error; err != nil {
			return fmt.Errorf("count the stranded XRPL intents: %w", err)
		}
		if signed == 0 {
			reason = unsignedClaimCode
		}
	}
	if err := outbound.ReleaseHolds(tx, candidate.WithdrawalID, owner, reason); err != nil {
		return err
	}
	// ck_withdrawals_prebroadcast refuses a queued withdrawal that still carries
	// tx_hash or broadcast_at.
	requeued := tx.Exec(`
		UPDATE withdrawals
		   SET status = 'queued',
		       next_attempt_at = clock_timestamp() + make_interval(secs => ? / 1000000.0),
		       tx_hash = NULL, broadcast_at = NULL,
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       last_error = ?, last_error_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status IN ('signing', 'broadcast')
	`, retryDelay.Microseconds(), reason, candidate.WithdrawalID)
	if requeued.Error != nil {
		return fmt.Errorf("requeue the unsent XRPL withdrawal: %w", requeued.Error)
	}
	if requeued.RowsAffected != 1 {
		return ErrStateConflict
	}
	return nil
}

// FailUnsignedClaim closes a claimed withdrawal the project cannot cover; the
// body and the intent refusal are the shared lane's.
func (s *Store) FailUnsignedClaim(ctx context.Context, lease Lease, code, message string) error {
	if s == nil || s.lane == nil {
		return ErrInvalidStore
	}
	// XRPL keys a live sequence per withdrawal and has no "still live" state
	// of its own; a signed intent under this fence surfaces as the shared
	// refusal and belongs to the sequence's own recovery.
	return s.lane.FailUnsignedClaim(ctx, lease, code, message)
}

// ReleaseClaim returns a claimed withdrawal to the queue after a signing that
// never produced a transaction; Claim only matches `queued`.
func (s *Store) ReleaseClaim(
	ctx context.Context, lease Lease, retryDelay time.Duration, code string,
) error {
	if s == nil || s.lane == nil {
		return ErrInvalidStore
	}
	if strings.TrimSpace(code) == "" {
		return fmt.Errorf("%w: a safe error code is required", ErrInvalidStore)
	}
	return s.lane.ReleaseClaim(ctx, lease, retryDelay, code)
}

// SettleNext posts the ledger side of one settled XRPL withdrawal, keyed on the
// signed intent's hash (at most one live sequence per withdrawal). A tec-class
// result was included and charged its fee but moved nothing: the fee posts, the
// principal is released, and the withdrawal fails terminally because the
// sequence is consumed.
func (s *Store) SettleNext(ctx context.Context, owner string) error {
	if s == nil || s.lane == nil {
		return ErrInvalidStore
	}
	return s.lane.SettleNext(ctx, owner,
		"the XRPL transaction was included but its result was not tesSUCCESS")
}
