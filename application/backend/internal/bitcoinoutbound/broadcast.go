package bitcoinoutbound

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/outbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var ErrStateConflict = outbound.ErrStateConflict

// Broadcast sends the exact signed bytes and records what the node said.
//
// BITCOIN NEEDS NO EXPIRY SWEEP, and this is why. On Tron a failed send leaves
// the withdrawal in `signing` until its expiration proves the transaction dead;
// on EVM a reconciliation lane reconstructs the answer from nonce state.
// Bitcoin needs neither, because retrying is safe UNCONDITIONALLY: the next
// attempt spends the SAME outpoints, and the chain guarantees that at most one
// transaction spending them can ever confirm. So even a send whose outcome is
// unknown — which might be propagating right now — can be re-signed and re-sent
// without any risk of paying twice. The coins stay reserved. They must:
// migration 42 refuses to release a signed reservation, and it is exactly that
// shared coin set which makes the retry safe rather than a second payment.
func (s *Store) Broadcast(
	ctx context.Context,
	prepared PreparedTransaction,
	retryDelay time.Duration,
	send func(context.Context, []byte) (SendOutcome, string, error),
) (SendOutcome, error) {
	if s == nil || s.lane == nil || send == nil {
		return "", ErrInvalidStore
	}
	return s.lane.Broadcast(ctx, prepared.Prepared, outbound.RequeueUnlessAccepted, retryDelay,
		func(ctx context.Context, wire []byte) (SendOutcome, string, error) {
			outcome, providerReference, sendErr := send(ctx, wire)
			if sendErr != nil && outcome != SendRejected {
				// A transport failure never reached a decision. Only the node's
				// own stated refusal is a rejection.
				outcome = SendAmbiguous
			}
			if outcome == SendAccepted && strings.TrimSpace(providerReference) == "" {
				// A node that answers "already in the UTXO set" acknowledges the
				// transaction without echoing its txid, so the send returns an
				// empty reference. The attempt row requires one for an accepted
				// status (migration 4), and this is the ONLY recovery path for a
				// crash after send — leaving it empty rolls the write back and
				// re-strands exactly the withdrawal this is here to rescue.
				//
				// The txid is not invented: it is the identity of the bytes that
				// were sent, which is what a provider reference means here in
				// the first place.
				providerReference = prepared.TxID
			}
			return outcome, providerReference, sendErr
		})
}

// RecoverStrandedSend finishes a send whose worker died before it could record
// the outcome. It reports ErrNoWork when nothing is stranded.
//
// # The state, and why nothing else can move it
//
// Broadcast sends before it writes, for the reason above. A process that dies in
// that window leaves the withdrawal in `signing` with a lapsed lease, its
// broadcast attempt still `started`, and its signed bytes durable — possibly
// already on the network. Every ordinary path is closed to that row: the claim
// matches `queued` only, migration 8 refuses to hand a `signing` row to a second
// owner, and migration 12 refuses a NEW attempt whose fencing token differs from
// its intent's, which a re-claim would guarantee. Before this existed the
// withdrawal simply stayed there forever.
//
// # Why it re-SENDS rather than re-signs
//
// The persisted bytes are the transaction. Re-signing the same reservation at
// the same fee rate reproduces them exactly — the coins are pinned, the outputs
// follow, and the signatures are deterministic — and the schema refuses that
// twice over: the digest is unique per network, and the new attempt could not
// carry the old intent's fence. Sending the same bytes again is the only
// recovery the durable model admits, and it is safe unconditionally: an
// identical transaction is either already in the mempool, already confirmed, or
// absent, and a node reports the first two as acceptance rather than as a second
// payment.
//
// The attempt row is fenced, not the lease: two workers that both re-send push
// identical bytes, and only one of them can write the outcome.
func (s *Store) RecoverStrandedSend(
	ctx context.Context,
	networkIDs []uuid.UUID,
	retryDelay time.Duration,
	send func(context.Context, []byte) (SendOutcome, string, error),
) (SendOutcome, error) {
	if s == nil || s.db == nil || ctx == nil || send == nil || len(networkIDs) == 0 {
		return "", ErrInvalidStore
	}
	var stranded struct {
		WithdrawalID uuid.UUID `gorm:"column:withdrawal_id"`
		Fence        int64     `gorm:"column:lease_fencing_token"`
		IntentID     uuid.UUID `gorm:"column:signed_transaction_intent_id"`
		AttemptID    uuid.UUID `gorm:"column:attempt_id"`
		AttemptToken uuid.UUID `gorm:"column:attempt_token"`
		TxID         string    `gorm:"column:tx_hash"`
		Wire         []byte    `gorm:"column:signed_transaction_bytes"`
		Digest       []byte    `gorm:"column:signed_transaction_sha256"`
	}
	result := s.db.WithContext(ctx).Raw(`
		SELECT withdrawal.id AS withdrawal_id, withdrawal.lease_fencing_token,
		       intent.id AS signed_transaction_intent_id,
		       attempt.id AS attempt_id, attempt.attempt_token,
		       intent.tx_hash, intent.signed_transaction_bytes,
		       intent.signed_transaction_sha256
		  FROM withdrawals AS withdrawal
		  JOIN chain_runtime_identities AS runtime
		    ON runtime.blockchain_id = withdrawal.blockchain_id
		   AND runtime.namespace = 'bip122'
		   AND runtime.activated_at <= clock_timestamp()
		  JOIN outbound_broadcast_attempts AS attempt
		    ON attempt.withdrawal_id = withdrawal.id
		   AND attempt.blockchain_id = withdrawal.blockchain_id
		   AND attempt.withdrawal_fencing_token = withdrawal.lease_fencing_token
		   AND attempt.status = 'started'
		  JOIN signed_transaction_intents AS intent
		    ON intent.id = attempt.signed_transaction_intent_id
		 WHERE withdrawal.blockchain_id IN ?
		   AND withdrawal.status = 'signing'
		   AND withdrawal.lease_expires_at <= clock_timestamp()
		 ORDER BY withdrawal.lease_expires_at, withdrawal.id
		 LIMIT 1
	`, networkIDs).Scan(&stranded)
	if result.Error != nil {
		return "", fmt.Errorf("load a stranded Bitcoin send: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return "", ErrNoWork
	}
	// The digest is stored so tampering between signing and broadcast is
	// detectable, and this is the one path that reads the bytes back out of the
	// database rather than holding the ones it just signed.
	if digest := sha256.Sum256(stranded.Wire); !bytes.Equal(digest[:], stranded.Digest) {
		return "", fmt.Errorf(
			"%w: stored Bitcoin transaction %s does not match its recorded digest",
			ErrStateConflict, stranded.IntentID)
	}
	return s.Broadcast(ctx, PreparedTransaction{
		Prepared: outbound.PreparedFrom(
			stranded.WithdrawalID, stranded.Fence, stranded.IntentID,
			stranded.AttemptID, stranded.AttemptToken, stranded.TxID, stranded.Wire),
		TxID: stranded.TxID,
	}, retryDelay, send)
}

// ErrNothingLanded is the ordinary idle outcome of the adoption lane.
var ErrNothingLanded = errors.New("no Bitcoin withdrawal has a landed transaction to adopt")

// AdoptedTransaction is one signed Bitcoin transaction found on chain after its
// withdrawal had already been requeued or left signing.
type AdoptedTransaction struct {
	WithdrawalID uuid.UUID
	TxID         string
}

// AdoptLandedTransaction moves a withdrawal onto the settlement path when the
// chain shows one of its own transactions, whatever state the lane left it in.
//
// # The state this rescues, and why nothing else could
//
// Broadcast requeues on any outcome that is not a clean acceptance, and that is
// right on its own terms: the retry spends the SAME outpoints, so at most one of
// the two can ever confirm. What it does not survive is the original confirming
// afterwards. Canonical ingestion then marks those coins spent and CONSUMES the
// reservation, and from that moment every route was closed:
//
//   - settlement claims `broadcast` and `confirming` only, so it never looked;
//   - a retry finds no active reservation, and migration 42 refuses a second
//     intent over different coins — correctly, because the first transaction is
//     on chain;
//   - so the withdrawal sat queued with both ledger holds live against a payment
//     the recipient had already received.
//
// Migration 42 kept that from becoming a second payment. Nothing made it
// finishable, which is what this does.
//
// # Why it adopts ANY of the withdrawal's intents, not the newest
//
// The reachable sequence is that an EARLIER attempt lands: attempt 1 accepted
// but its reply lost, attempt 2 fee-bumped and refused as a mempool conflict,
// attempt 1 confirming. Every intent of one withdrawal is bound to one
// reservation and therefore to one set of outpoints, so whichever landed is the
// payment this withdrawal made — and settlement already prices it by the landed
// txid rather than by the newest intent.
//
// A live signing episode is left alone: its worker may be inside Broadcast right
// now, and that path writes the same transition itself.
func (s *Store) AdoptLandedTransaction(
	ctx context.Context, networkIDs []uuid.UUID,
) (AdoptedTransaction, error) {
	if s == nil || s.db == nil || ctx == nil || len(networkIDs) == 0 {
		return AdoptedTransaction{}, ErrInvalidStore
	}
	var adopted AdoptedTransaction
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row struct {
			WithdrawalID uuid.UUID `gorm:"column:withdrawal_id"`
			Status       string    `gorm:"column:status"`
			IntentID     uuid.UUID `gorm:"column:intent_id"`
			TxID         string    `gorm:"column:txid"`
		}
		result := tx.Raw(`
			SELECT withdrawal.id AS withdrawal_id, withdrawal.status,
			       intent.signed_transaction_intent_id AS intent_id, intent.txid
			  FROM withdrawals AS withdrawal
			  JOIN chain_runtime_identities AS runtime
			    ON runtime.blockchain_id = withdrawal.blockchain_id
			   AND runtime.namespace = 'bip122'
			   AND runtime.activated_at <= clock_timestamp()
			  JOIN bitcoin_transaction_intents AS intent
			    ON intent.withdrawal_id = withdrawal.id
			   AND intent.blockchain_id = withdrawal.blockchain_id
			  -- The deployment's OWN ingested chain, not a node's assertion. A
			  -- detected transaction is enough: waiting for confirmation would
			  -- leave the row claimable for a re-signing in the meantime.
			  JOIN chain_transactions AS landed
			    ON landed.blockchain_id = intent.blockchain_id
			   AND landed.tx_hash = intent.txid
			   AND landed.state <> 'reverted'
			 WHERE withdrawal.blockchain_id IN ?
			   AND withdrawal.status IN ('queued', 'signing')
			   AND (withdrawal.status = 'queued' OR
			        withdrawal.lease_expires_at <= clock_timestamp())
			 ORDER BY withdrawal.created_at, intent.txid
			 LIMIT 1
			   FOR UPDATE OF withdrawal SKIP LOCKED
		`, networkIDs).Scan(&row)
		if result.Error != nil {
			return fmt.Errorf("load a landed Bitcoin transaction: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrNothingLanded
		}

		// The same write an accepted send performs. next_attempt_at and the lease
		// are cleared because the table's own CHECKs require both to be absent
		// outside the states that own them.
		moved := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'broadcast', tx_hash = ?, broadcast_at = clock_timestamp(),
			       next_attempt_at = NULL,
			       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
			       updated_at = clock_timestamp()
			 WHERE id = ? AND status = ?
		`, row.TxID, row.WithdrawalID, row.Status)
		if moved.Error != nil {
			return fmt.Errorf("adopt the landed Bitcoin transaction: %w", moved.Error)
		}
		if moved.RowsAffected != 1 {
			return ErrStateConflict
		}

		// A crash between send and outcome leaves the attempt open. The chain has
		// now answered the question that attempt was asking, so it is closed with
		// the transaction's own id as its reference — leaving it `started` forever
		// would keep it in the stranded-send index and in every operator read of
		// sends still in flight.
		closed := tx.Exec(`
			UPDATE outbound_broadcast_attempts
			   SET status = 'accepted', provider_reference = ?,
			       completed_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE signed_transaction_intent_id = ? AND status = 'started'
		`, row.TxID, row.IntentID)
		if closed.Error != nil {
			return fmt.Errorf("close the adopted Bitcoin send attempt: %w", closed.Error)
		}

		adopted = AdoptedTransaction{WithdrawalID: row.WithdrawalID, TxID: row.TxID}
		return nil
	})
	if err != nil {
		return AdoptedTransaction{}, err
	}
	return adopted, nil
}

// safeErrorCode is a CODE, not a message. The column is named
// last_safe_error_code because its contents are safe to surface, and a raw Go
// error string is not: it can carry an address, an amount, or a node's reply.
type safeErrorCode string

const (
	CodeSigningFailed          safeErrorCode = "signing_failed"
	CodeFeeEstimateUnavailable safeErrorCode = "fee_estimate_unavailable"
	CodeInsufficientFunds      safeErrorCode = "insufficient_funds"
)

// ReleaseClaim returns a claimed withdrawal to the queue after a signing that
// never produced a transaction.
//
// The lane's design note — a rejected or unknown send can simply requeue, so
// there is no expiry sweep — is about BROADCAST outcomes. It does not cover the
// signing step, and Claim moves a withdrawal to `signing` in its own transaction
// before PrepareSignedTransaction runs. Since Claim only ever matches `queued`,
// anything that fails in between leaves the withdrawal in `signing` where no
// worker can ever claim it again: a fee estimate outside policy, a treasury that
// cannot cover the payment, more coins needed than one transaction may hold.
// Those are the ORDINARY failures, and every one of them was terminal.
//
// Nothing durable is being undone here. PrepareSignedTransaction is a single
// transaction, so a failure inside it has already rolled back its reservation and
// its intent; what survives is only the claim itself.
func (s *Store) ReleaseClaim(
	ctx context.Context, lease Lease, retryDelay time.Duration, code safeErrorCode,
) error {
	if s == nil || s.lane == nil {
		return ErrInvalidStore
	}
	if strings.TrimSpace(string(code)) == "" {
		return fmt.Errorf("%w: a safe error code is required", ErrInvalidStore)
	}
	return s.lane.ReleaseClaim(ctx, lease, retryDelay, string(code))
}
