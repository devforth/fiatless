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
	// nothing yet proves what happened to it". Neither is an error, and the
	// difference is not one this worker may act on.
	ErrNothingToRecover = errors.New("no stranded XRPL withdrawal can be resolved yet")
)

// Broadcast submits the exact signed blob and records what rippled said.
//
// # Why only a REJECTED send requeues
//
// Requeue means re-sign and re-send, and that is safe only against a
// transaction that is known dead. rippled rejecting a submit says exactly that:
// the transaction can never apply as written and nothing consumed the sequence,
// so the retry re-reads the same one — which migration 44 admits precisely
// because the chain would pick at most one of the two.
//
// An AMBIGUOUS send establishes nothing. The submit may already be queued at the
// node and can still validate at any ledger up to the signed
// LastLedgerSequence. A re-signed transaction takes a NEW sequence, so both can
// validate and the customer is paid twice. So it PARKS in `broadcast`, where an
// accepted send goes: settlement keys on the intent's hash for `broadcast` rows,
// so a transaction that does land settles with no further work, and Recover
// frees the rest once the chain has been ingested past the window with the hash
// nowhere on it.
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

// strandedWithdrawal is one row the recovery lane may act on, together with the
// evidence that decides WHICH action.
type strandedWithdrawal struct {
	WithdrawalID uuid.UUID `gorm:"column:withdrawal_id"`
	Status       string    `gorm:"column:status"`
	Fence        int64     `gorm:"column:lease_fencing_token"`
	LandedHash   string    `gorm:"column:landed_hash"`
	Exhausted    bool      `gorm:"column:exhausted"`
}

// unsignedClaimCode is what a claim that never produced a signature records. It
// is distinct from the window code on purpose: one says "we signed and it never
// landed", the other says "we never signed at all", and an operator reading the
// row should not have to guess which crash they are looking at.
const (
	unsignedClaimCode = "signing_never_produced_a_transaction"
	windowClosedCode  = "ledger_window_closed_without_inclusion"
	exhaustedCode     = outbound.AttemptsExhaustedCode
)

// Recover resolves one withdrawal that no other loop can finish.
//
// # What is stranded, and why nothing else frees it
//
// Claim reads only `queued`. Broadcast writes only from `signing` under its own
// fencing token. Settlement claims only `broadcast` and `confirming`. And the
// generic reaper deliberately refuses any withdrawal with a signed intent,
// because whether a signed transaction can still land is a chain-specific
// question. So a replica that dies between signing and submitting, or between
// submitting and recording, leaves a row in `signing` that every other loop
// steps over — holding the customer's balance, forever.
//
// This loop is where that question gets answered, and it only ever answers it
// with evidence:
//
//	adopt    a transaction carrying one of this withdrawal's own signed hashes is
//	         in this deployment's ingested chain. That is the exact-hash proof,
//	         and it is decisive: the money left. The row moves to `broadcast`
//	         carrying that hash, which is exactly where settlement looks.
//	requeue  either nothing was ever signed — a crash between the claim and the
//	         signing transaction, so there is no transaction to land — or
//	         xrpl_signed_send_is_provably_absent holds: this deployment has
//	         ingested past every window and no hash is on chain.
//	fail     the same absence, with no attempts left. Terminal, holds released.
//	park     none of the above. The row is left exactly as it is, holds intact.
//
// # Why the horizon is ours and not a node's
//
// Both proofs read the canonical checkpoint this deployment actually ingested.
// A node's `validated` ledger index answers a different question — a
// load-balanced pool can be ahead of our own scanner — and believing it would
// declare a live transaction dead and re-sign over it at a new sequence.
//
// # Why lease expiry gates `signing` but never justifies anything
//
// An unexpired lease means a worker may still be mid-flight, and racing it would
// invalidate its fencing token between its submit and its record. So expiry is
// what makes a row ELIGIBLE to be looked at. What is done to it is still decided
// by the evidence above: an expired lease alone moves nothing.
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
// deployment has already ingested under one of its own signed hashes.
//
// # Why it lands in `broadcast` rather than settling here
//
// `broadcast` is where an accepted send goes, and settlement claims it by the
// intent's hash. Adopting therefore rejoins the ordinary path rather than
// forking a second settlement route that would have to be kept in step with it.
// The transaction need not be confirmed yet; settlement waits for that.
//
// # Why the schema and not this function decides
//
// Both queued -> broadcast and signing -> broadcast are transitions the
// lifecycle trigger admits, and the queued one (migration 68) admits it ONLY
// carrying a hash this withdrawal signed that is on this deployment's ingested
// chain. So the statement below cannot adopt the wrong transaction even if this
// function's query were wrong: it would be refused at the trigger.
//
// next_attempt_at is cleared with the status because ck_withdrawals_queue ties
// them together, and the attempt count is deliberately NOT touched: adopting
// evidence is not a delivery attempt, and charging one would let a withdrawal
// run out of attempts while its money is on chain.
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
// signed can pay anyone.
//
// # Why a closed window is not on its own the proof
//
// Once a ledger at or above an intent's LastLedgerSequence is validated, that
// transaction can never be included AGAIN — but it says nothing about whether it
// was already included. Requeueing on window closure alone would re-sign at a
// new sequence over a payment that already left. So the predicate above is an
// absence, and for the broadcast -> queued transition the schema enforces the
// same one independently: this function only chooses which row to offer it.
func requeueStranded(
	tx *gorm.DB, candidate strandedWithdrawal, owner string, retryDelay time.Duration,
) error {
	reason := windowClosedCode
	if candidate.Status == "signing" {
		// Distinguishable only here: by the time the row is queued again, the
		// evidence of which crash it was is gone.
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
	// tx_hash and broadcast_at go with the status: ck_withdrawals_prebroadcast
	// refuses a queued withdrawal that still claims a broadcast, and keeping them
	// would advertise a transaction this proved never existed.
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

// ReleaseClaim returns a claimed withdrawal to the queue after a signing that
// never produced a transaction. Claim only matches `queued`, so without this
// every ordinary signing failure would strand the withdrawal permanently.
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

// SettleNext posts the ledger side of one settled XRPL withdrawal.
//
// It keys on the signed intent's hash, which is unambiguous here: migration 44
// permits at most one live sequence per withdrawal, so only one transaction can
// be included. A tec-class result is a transaction that was included in a
// validated ledger, charged its fee, and moved no XRP: the fee posts — that is
// what "tec" means — the principal is released, and the withdrawal is failed
// terminally, because the result CONSUMED the account sequence and a retry
// would be an entirely new payment at a new sequence.
func (s *Store) SettleNext(ctx context.Context, owner string) error {
	if s == nil || s.lane == nil {
		return ErrInvalidStore
	}
	return s.lane.SettleNext(ctx, owner,
		"the XRPL transaction was included but its result was not tesSUCCESS")
}
