package xrploutbound

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	ErrNothingToSettle = outbound.ErrNothingToSettle
	// Both "nothing stranded" and "stranded, but nothing yet proves what happened".
	ErrNothingToRecover = errors.New("no stranded XRPL withdrawal can be resolved yet")
)

// Only a rejected send requeues; an ambiguous one parks, as a re-sign at a new sequence could also land.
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

type strandedWithdrawal struct {
	WithdrawalID uuid.UUID `gorm:"column:withdrawal_id"`
	BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
	Status       string    `gorm:"column:status"`
	Fence        int64     `gorm:"column:lease_fencing_token"`
	LandedHash   string    `gorm:"column:landed_hash"`
	Exhausted    bool      `gorm:"column:exhausted"`
	Signed       bool      `gorm:"column:signed"`
	// The account its sends leave: a sweep's deposit address, every other kind's the treasury.
	Source string `gorm:"column:source_address"`
}

const (
	unsignedClaimCode = "signing_never_produced_a_transaction"
	windowClosedCode  = "ledger_window_closed_without_inclusion"
	exhaustedCode     = outbound.AttemptsExhaustedCode
)

// The first pass found a withdrawal whose earlier sends need their account's sequence from the node.
type accountNeeded string

func (address accountNeeded) Error() string {
	return "the XRPL account state of " + string(address) + " is needed"
}

// An account's state as the node answered it for that address.
type sourceAccount struct {
	address string
	state   AccountState
}

// Acts only on the ingested chain, never a node's validated index, which can run ahead of the scanner.
// An expired lease only makes a `signing` row eligible; it proves nothing.
// account is read only for a withdrawal whose earlier sends need it, at the account they leave, outside the transaction.
func (s *Store) Recover(
	ctx context.Context, owner string, networkIDs []uuid.UUID, retryDelay time.Duration,
	account func(ctx context.Context, address string) (AccountState, error),
) error {
	// An account the node does not answer is passed over this pass: one deposit's failing read must not hold the rest.
	var unread []string
	var failed []error
	for range recoveryAccountReads {
		err := s.recover(ctx, owner, networkIDs, retryDelay, nil, unread)
		var needed accountNeeded
		if !errors.As(err, &needed) {
			return withUnread(err, failed)
		}
		if account == nil {
			return fmt.Errorf("%w: recovery has no account reader", ErrInvalidStore)
		}
		state, err := account(ctx, string(needed))
		if err != nil {
			unread = append(unread, string(needed))
			failed = append(failed, fmt.Errorf("read the XRPL account sequence of %s: %w", string(needed), err))
			continue
		}
		err = s.recover(ctx, owner, networkIDs, retryDelay, &sourceAccount{address: string(needed), state: state},
			unread)
		if errors.As(err, &needed) {
			// Another account's withdrawal came first meanwhile; the next pass reads that account.
			err = ErrNothingToRecover
		}
		return withUnread(err, failed)
	}
	return errors.Join(failed...)
}

// The most accounts one recovery pass reads.
const recoveryAccountReads = 8

// An unread account is the pass's news even when nothing else was left to recover.
func withUnread(err error, failed []error) error {
	if len(failed) == 0 {
		return err
	}
	if errors.Is(err, ErrNothingToRecover) {
		err = nil
	}
	return errors.Join(append(failed, err)...)
}

func (s *Store) recover(
	ctx context.Context, owner string, networkIDs []uuid.UUID, retryDelay time.Duration, account *sourceAccount,
	unread []string,
) error {
	if s == nil || s.db == nil || ctx == nil || owner == "" || len(networkIDs) == 0 {
		return ErrInvalidStore
	}
	var held uuid.UUID
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var candidate strandedWithdrawal
		result := tx.Raw(`
			SELECT withdrawal.id AS withdrawal_id, withdrawal.blockchain_id, withdrawal.status,
			       withdrawal.lease_fencing_token,
			       COALESCE(landed.tx_hash, '') AS landed_hash,
			       `+sqlfrag.WithdrawalExhausted+` AS exhausted,
			       EXISTS (SELECT 1 FROM signed_transaction_intents AS intent
			                WHERE intent.withdrawal_id = withdrawal.id
			                  AND intent.blockchain_id = withdrawal.blockchain_id) AS signed,
			       source.address AS source_address
			  FROM withdrawals AS withdrawal
			 CROSS JOIN LATERAL (
			      SELECT COALESCE(withdrawal.source_address, (
			                 SELECT signer.main_address FROM chain_signer_bindings AS signer
			                  WHERE signer.blockchain_id = withdrawal.blockchain_id), '') AS address
			  ) AS source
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
			   AND source.address <> ALL(CAST(@unread AS text[]))
			   AND withdrawal.status IN ('queued', 'signing', 'broadcast')`+s.ownKinds("withdrawal")+unparked("withdrawal")+`
			   AND (withdrawal.status <> 'signing' OR
			        withdrawal.lease_expires_at < clock_timestamp())
			   AND (
			       -- exact evidence, for a row not already following it
			       (landed.tx_hash IS NOT NULL AND withdrawal.status <> 'broadcast')
			       -- a claim that died before it signed anything
			    OR (withdrawal.status = 'signing' AND NOT EXISTS (
			            SELECT 1
			              FROM signed_transaction_intents AS intent
			             WHERE intent.withdrawal_id = withdrawal.id
			               AND intent.blockchain_id = withdrawal.blockchain_id))
			       -- proven absence. A queued row is left to its own lane unless
			       -- it has no attempts left, because requeueing an already
			       -- queued row every cycle is a busy loop, not a recovery.
			    OR (xrpl_signed_send_is_provably_absent(
			            withdrawal.id, withdrawal.blockchain_id)
			        AND (withdrawal.status <> 'queued' OR `+sqlfrag.WithdrawalExhausted+`))
			   )
			 ORDER BY withdrawal.updated_at
			 LIMIT 1
			   FOR UPDATE OF withdrawal SKIP LOCKED
		`, map[string]any{"networks": networkIDs, "unread": sqlfrag.TextArray(unread)}).Scan(&candidate)
		if result.Error != nil {
			return fmt.Errorf("find a stranded XRPL withdrawal: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrNothingToRecover
		}
		if candidate.LandedHash != "" {
			return adoptLandedTransaction(tx, candidate)
		}
		stranded, err := stillStranded(tx, candidate.WithdrawalID)
		if err != nil {
			return err
		}
		if !stranded {
			// Signed while the lock ran: its window or its landing decides it later.
			return ErrNothingToRecover
		}
		// Only its own account's sequence says whether one of its sends used it (XRPL-27).
		var state *AccountState
		if account != nil && account.address == candidate.Source {
			state = &account.state
		}
		check, intentID, err := checkUsedSequences(tx, candidate.WithdrawalID, candidate.BlockchainID, state)
		switch {
		case err != nil:
			return err
		case check == sequencePending && state == nil:
			return accountNeeded(candidate.Source)
		case check == sequencePending:
			return ErrNothingToRecover
		case check == sequenceHeld:
			held = candidate.WithdrawalID
			return holdForOperator(tx, candidate.WithdrawalID, candidate.BlockchainID, intentID, candidate.Fence, owner)
		}
		// An unsigned claim's last attempt requeues too: the withdrawal reaper fails it.
		if candidate.Exhausted && candidate.Signed {
			return outbound.FailExhausted(tx, candidate.WithdrawalID, candidate.Fence, owner)
		}
		return requeueStranded(tx, candidate, owner, retryDelay)
	})
	if err == nil && held != uuid.Nil {
		logSequenceHold(held)
	}
	return err
}

// Judged again after the lock: its snapshot misses a signing that committed while it ran, which never updates the row.
func stillStranded(tx *gorm.DB, withdrawalID uuid.UUID) (bool, error) {
	var stranded bool
	if err := tx.Raw(`
		SELECT NOT EXISTS (
		           SELECT 1 FROM signed_transaction_intents AS intent
		            WHERE intent.withdrawal_id = withdrawal.id
		              AND intent.blockchain_id = withdrawal.blockchain_id)
		    OR xrpl_signed_send_is_provably_absent(withdrawal.id, withdrawal.blockchain_id)
		  FROM withdrawals AS withdrawal
		 WHERE withdrawal.id = ?`, withdrawalID).Row().Scan(&stranded); err != nil {
		return false, fmt.Errorf("re-read the stranded XRPL withdrawal: %w", err)
	}
	return stranded, nil
}

// Sets the payout aside for an operator, queued with its holds, so it reads set_aside until the case closes.
func holdForOperator(tx *gorm.DB, withdrawalID, blockchainID, intentID uuid.UUID, fence int64, owner string) error {
	caseID := uuid.New()
	if err := tx.Exec(`
		INSERT INTO outbound_reconciliation_cases (
			id, blockchain_id, withdrawal_id, signed_transaction_intent_id, reason_code, status, created_by)
		VALUES (?, ?, ?, ?, ?, 'pending', ?)
	`, caseID, blockchainID, withdrawalID, intentID, sequenceUsedUnseenCode, owner).Error; err != nil {
		return fmt.Errorf("open the XRPL operator case: %w", err)
	}
	parked := tx.Exec(`
		UPDATE outbound_reconciliation_cases
		   SET status = 'operator_attention', next_attempt_at = NULL,
		       attention_reason_code = ?, attention_requested_at = clock_timestamp(),
		       last_safe_error_code = ?, last_error_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'pending'
	`, sequenceUsedUnseenCode, sequenceUsedUnseenCode, caseID)
	if parked.Error != nil {
		return fmt.Errorf("fence the XRPL operator case: %w", parked.Error)
	}
	// ck_withdrawals_prebroadcast refuses a queued row that keeps tx_hash or broadcast_at.
	held := tx.Exec(`
		UPDATE withdrawals
		   SET status = 'queued', next_attempt_at = clock_timestamp(), tx_hash = NULL, broadcast_at = NULL,
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       last_error = ?, last_error_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ? AND status IN ('queued', 'signing', 'broadcast') AND lease_fencing_token = ?
	`, sequenceUsedUnseenCode, withdrawalID, fence)
	if held.Error != nil {
		return fmt.Errorf("set the XRPL payout aside: %w", held.Error)
	}
	if parked.RowsAffected != 1 || held.RowsAffected != 1 {
		return ErrStateConflict
	}
	return nil
}

// Under the claim, before anything signs the payout again or fails it: a hold spends only the attempt the claim took.
func (s *Store) holdIfSequenceUsed(ctx context.Context, lease Lease, account AccountState) (sequenceCheck, error) {
	var check sequenceCheck
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var intentID uuid.UUID
		var err error
		check, intentID, err = checkUsedSequences(tx, lease.WithdrawalID, lease.BlockchainID, &account)
		if err != nil || check != sequenceHeld {
			return err
		}
		return holdForOperator(tx, lease.WithdrawalID, lease.BlockchainID, intentID, lease.FencingToken, lease.Owner)
	})
	return check, err
}

// attempt_count is untouched: adopting evidence is not a delivery attempt.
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

// A closed window alone is no proof: it says the transaction cannot land again, not that it never did.
func requeueStranded(
	tx *gorm.DB, candidate strandedWithdrawal, owner string, retryDelay time.Duration,
) error {
	reason := windowClosedCode
	if candidate.Status == "signing" {
		// Only distinguishable now; once requeued, which crash it was is lost.
		var signed int64
		if err := tx.Raw(`
			SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = ?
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
	// ck_withdrawals_prebroadcast refuses a queued row that keeps tx_hash or broadcast_at.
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
	return outbound.SupersedeByProof(tx, candidate.WithdrawalID, owner, reason)
}

func (s *Store) FailUnsignedClaim(ctx context.Context, lease Lease, code, message string) error {
	if s == nil || s.lane == nil {
		return ErrInvalidStore
	}
	// No ErrStillLive translation: a signed intent here belongs to the sequence's own recovery.
	return s.lane.FailUnsignedClaim(ctx, lease, code, message)
}

func (s *Store) ReleaseClaim(
	ctx context.Context, lease Lease, retryDelay time.Duration, code string,
) error {
	if s == nil || s.lane == nil {
		return ErrInvalidStore
	}
	return s.lane.ReleaseClaim(ctx, lease, retryDelay, code)
}

// A tec result burned its fee and sequence but moved nothing: the fee posts and the withdrawal fails.
func (s *Store) SettleNext(ctx context.Context, owner string) error {
	if s == nil || s.lane == nil {
		return ErrInvalidStore
	}
	return s.lane.SettleNext(ctx, owner,
		"the XRPL transaction was included but its result was not tesSUCCESS")
}
