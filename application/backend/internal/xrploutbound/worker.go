package xrploutbound

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	ErrNothingToSettle = errors.New("no XRPL withdrawal is ready to settle")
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
	if s == nil || s.db == nil || ctx == nil || send == nil ||
		prepared.BroadcastAttemptID == uuid.Nil {
		return "", ErrInvalidStore
	}
	outcome, reference, sendErr := send(ctx, prepared.SignedBlob())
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
			return fmt.Errorf("record XRPL broadcast outcome: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrStateConflict
		}
		// Accepted and ambiguous share this branch on purpose: what the node
		// answered is recorded on the attempt above, and the withdrawal's own
		// state must describe what could still happen to the money, which for
		// both is "a signed transaction may be included".
		if outcome != SendRejected {
			moved := tx.Exec(`
				UPDATE withdrawals
				   SET status = 'broadcast', tx_hash = ?, broadcast_at = clock_timestamp(),
				       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
				       updated_at = clock_timestamp()
				 WHERE id = ? AND status = 'signing' AND lease_fencing_token = ?
			`, prepared.TxHash, prepared.WithdrawalID, prepared.WithdrawalFencingToken)
			if moved.Error != nil {
				return fmt.Errorf("mark XRPL withdrawal broadcast: %w", moved.Error)
			}
			if moved.RowsAffected != 1 {
				return ErrStateConflict
			}
			return nil
		}
		requeued := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'queued',
			       next_attempt_at = clock_timestamp() + make_interval(secs => ? / 1000000.0),
			       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
			       updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'signing' AND lease_fencing_token = ?
		`, retryDelay.Microseconds(), prepared.WithdrawalID, prepared.WithdrawalFencingToken)
		if requeued.Error != nil {
			return fmt.Errorf("requeue the XRPL withdrawal: %w", requeued.Error)
		}
		if requeued.RowsAffected != 1 {
			return ErrStateConflict
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return outcome, nil
}

// strandedWithdrawal is one row the recovery lane may act on, together with the
// evidence that decides WHICH action.
type strandedWithdrawal struct {
	WithdrawalID uuid.UUID `gorm:"column:withdrawal_id"`
	Status       string    `gorm:"column:status"`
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
	exhaustedCode     = "attempts_exhausted"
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
			return failExhausted(tx, candidate, owner)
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
	if err := releaseHolds(tx, candidate.WithdrawalID, owner, reason); err != nil {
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

// failExhausted closes a withdrawal that has no attempts left and provably
// nothing on chain.
//
// The generic reaper cannot do this: it refuses every withdrawal with a signed
// intent, because "can this signed transaction still land" is a chain-specific
// question. Here it has an answer, so the row can be closed honestly — and it
// MUST be, or the holds it took stay active forever against a withdrawal no lane
// will ever claim again.
func failExhausted(tx *gorm.DB, candidate strandedWithdrawal, owner string) error {
	if err := releaseHolds(tx, candidate.WithdrawalID, owner, exhaustedCode); err != nil {
		return err
	}
	failed := tx.Exec(`
		UPDATE withdrawals
		   SET status = 'failed', failure_code = ?,
		       failure_message = 'every delivery attempt was spent and no signed transaction reached the chain',
		       failure_retryable = FALSE,
		       next_attempt_at = NULL, tx_hash = NULL, broadcast_at = NULL,
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       last_error = ?, last_error_at = clock_timestamp(),
		       completed_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ? AND status IN ('queued', 'signing', 'broadcast')
	`, exhaustedCode, exhaustedCode, candidate.WithdrawalID)
	if failed.Error != nil {
		return fmt.Errorf("close the exhausted XRPL withdrawal: %w", failed.Error)
	}
	if failed.RowsAffected != 1 {
		return ErrStateConflict
	}
	return nil
}

func releaseHolds(tx *gorm.DB, withdrawalID uuid.UUID, owner, reason string) error {
	released := tx.Exec(`
		UPDATE withdrawal_reservations
		   SET status = 'released', release_reason_code = ?,
		       released_by = ?, terminal_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE withdrawal_id = ? AND status = 'active'
	`, reason, owner, withdrawalID)
	if released.Error != nil {
		return fmt.Errorf("release the stranded XRPL holds: %w", released.Error)
	}
	return nil
}

// ReleaseClaim returns a claimed withdrawal to the queue after a signing that
// never produced a transaction. Claim only matches `queued`, so without this
// every ordinary signing failure would strand the withdrawal permanently.
func (s *Store) ReleaseClaim(
	ctx context.Context, lease Lease, retryDelay time.Duration, code string,
) error {
	if s == nil || s.db == nil || ctx == nil || lease.WithdrawalID == uuid.Nil {
		return ErrInvalidStore
	}
	if strings.TrimSpace(code) == "" {
		return fmt.Errorf("%w: a safe error code is required", ErrInvalidStore)
	}
	result := s.db.WithContext(ctx).Exec(`
		UPDATE withdrawals
		   SET status = 'queued',
		       next_attempt_at = clock_timestamp() + make_interval(secs => ? / 1000000.0),
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       last_error = ?, last_error_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'signing' AND lease_fencing_token = ?
	`, retryDelay.Microseconds(), code, lease.WithdrawalID, lease.FencingToken)
	if result.Error != nil {
		return fmt.Errorf("release the XRPL withdrawal claim: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrStateConflict
	}
	return nil
}

type settlementCandidate struct {
	WithdrawalID  uuid.UUID `gorm:"column:withdrawal_id"`
	ProjectID     uuid.UUID `gorm:"column:project_id"`
	BlockchainID  uuid.UUID `gorm:"column:blockchain_id"`
	TransactionID uuid.UUID `gorm:"column:transaction_id"`
	TxHash        string    `gorm:"column:tx_hash"`
	FeeText       string    `gorm:"column:fee"`
	Succeeded     bool      `gorm:"column:succeeded"`
}

// protocolExecutionFailed is the failure code an included-but-failed withdrawal
// takes, and it is not a free choice: migration 45's fee-settlement branch admits
// a `failed` withdrawal only when its failure_code is exactly this string, so any
// chain-flavoured code makes the fee posting unpostable and the lane cannot
// finish. What the chain actually said belongs in the message.
const protocolExecutionFailed = "protocol_execution_failed"

// SettleNext posts the ledger side of one settled XRPL withdrawal.
//
// It keys on the signed intent's hash, which is unambiguous here: migration 44
// permits at most one live sequence per withdrawal, so only one transaction can
// be included. Bitcoin cannot do this — its retries share coins and an earlier
// attempt may land — but XRPL's nonce makes the hash decisive.
//
// `succeeded IS NOT NULL` asks only that the scanner reached a VERDICT, which is
// all a claim may ask. Which verdict it reached decides confirmed versus failed,
// and that is read from candidate.Succeeded below — reading it in the predicate
// would leave every tec-class inclusion unclaimable, and therefore unsettleable,
// forever.
func (s *Store) SettleNext(ctx context.Context, owner string) error {
	if s == nil || s.db == nil || ctx == nil || owner == "" {
		return ErrInvalidStore
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var candidate settlementCandidate
		result := tx.Raw(`
			SELECT withdrawal.id AS withdrawal_id, withdrawal.project_id,
			       withdrawal.blockchain_id, transaction.id AS transaction_id,
			       transaction.tx_hash, transaction.fee::text AS fee,
			       transaction.succeeded
			  FROM withdrawals AS withdrawal
			  JOIN signed_transaction_intents AS intent
			    ON intent.withdrawal_id = withdrawal.id
			   AND intent.blockchain_id = withdrawal.blockchain_id
			   AND intent.protocol = 'xrpl'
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
			return fmt.Errorf("claim an XRPL settlement: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrNothingToSettle
		}

		now, err := databaseTime(tx)
		if err != nil {
			return err
		}
		// Link before posting: the settlement validator reads the transaction
		// through withdrawal.chain_transaction_id.
		linked := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'confirming', chain_transaction_id = ?, tx_hash = ?,
			       updated_at = ?
			 WHERE id = ? AND status IN ('broadcast', 'confirming')
		`, candidate.TransactionID, candidate.TxHash, now, candidate.WithdrawalID)
		if linked.Error != nil {
			return fmt.Errorf("link the XRPL withdrawal: %w", linked.Error)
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
			return fmt.Errorf("link the XRPL withdrawal project role: %w", err)
		}
		if err := settleHolds(tx, candidate, owner, now); err != nil {
			return err
		}
		return finishWithdrawal(tx, candidate, now)
	})
}

// finishWithdrawal takes the withdrawal to the terminal state the RESULT CODE
// says it reached.
//
// # Why `succeeded IS NOT NULL` was not enough
//
// The claim predicate only asks that the scanner reached a verdict. FALSE is a
// verdict: a tec-class result is a transaction that was included in a validated
// ledger, charged its fee, and moved no XRP. Confirming it debited the customer
// in full for a payment that never happened, and `confirmed` is terminal, so
// nothing downstream could undo it.
//
// # Why a tec failure is not retried
//
// `failed` is terminal and the lifecycle trigger refuses to move it, which is
// the point rather than a limitation. A tec result CONSUMED the account
// sequence, so the account has moved on and a retry would be an entirely new
// payment at a new sequence — a decision about whether to pay at all, not a
// resumption of this one. The principal is released instead, so the money is
// spendable again and an operator may raise a fresh withdrawal command knowing
// why the first did not land.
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
			"the XRPL transaction was included but its result was not tesSUCCESS",
			now, now, candidate.WithdrawalID,
		}
	}
	result := tx.Exec(statement, arguments...)
	if result.Error != nil {
		return fmt.Errorf("finish the XRPL withdrawal: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrStateConflict
	}
	return nil
}

// settleHolds posts the principal at what was held and the fee at what the
// scanner recorded. XRPL's fee is fixed at signing, so the two normally agree —
// but the validator compares them, so the recorded one is what must be posted.
//
// # What changes when the transaction failed
//
// Only the principal. The fee posts either way, because a tec-class result burns
// the fee exactly as a tesSUCCESS does — that is what "tec" means. The principal
// is RELEASED instead of posted: it never left the treasury, so debiting the
// customer for it would charge them for a payment that delivered nothing.
// Migration 45 is the referee here and not merely a second opinion — its
// principal branch requires withdrawal_status = 'confirmed', so a principal
// posting on this path is refused at COMMIT no matter what this function
// intends.
//
// Nothing posts the fee twice. Canonical ingestion materialises effects only for
// deposit-wallet custody and for the two sweep link tables, and the lone fee
// effect a tec failure produces sits on the SIGNER address, which is none of
// those — so this posting is the only one the fee ever gets.
func settleHolds(
	tx *gorm.DB, candidate settlementCandidate, owner string, now time.Time,
) error {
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
		 ORDER BY purpose
		   FOR UPDATE
	`, candidate.WithdrawalID).Scan(&holds).Error; err != nil {
		return fmt.Errorf("lock the XRPL withdrawal holds: %w", err)
	}
	if len(holds) == 0 {
		return ErrStateConflict
	}
	for _, hold := range holds {
		amountText := hold.Amount
		role := models.ProjectAssetPostingRolePrincipal
		if hold.Purpose == "network_fee" {
			role = models.ProjectAssetPostingRoleNetworkFee
			amountText = candidate.FeeText
		} else if !candidate.Succeeded {
			released := tx.Exec(`
				UPDATE withdrawal_reservations
				   SET status = 'released', release_reason_code = ?, released_by = ?,
				       terminal_at = ?, updated_at = ?
				 WHERE id = ? AND status = 'active' AND purpose = 'principal'
			`, protocolExecutionFailed, owner, now, now, hold.ID)
			if released.Error != nil {
				return fmt.Errorf("release the failed XRPL principal: %w", released.Error)
			}
			if released.RowsAffected != 1 {
				return ErrStateConflict
			}
			continue
		}
		amount, err := ledger.ParseExactAmount(amountText)
		if err != nil || amount.IsZero() {
			return fmt.Errorf("invalid settled XRPL %s amount %q", hold.Purpose, amountText)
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
			return fmt.Errorf("append the XRPL %s posting: %w", hold.Purpose, err)
		}
		result := tx.Exec(`
			UPDATE withdrawal_reservations
			   SET status = 'consumed', settlement_posting_id = ?,
			       terminal_at = ?, updated_at = ?
			 WHERE id = ? AND status = 'active'
		`, postingID, now, now, hold.ID)
		if result.Error != nil {
			return fmt.Errorf("consume the XRPL %s hold: %w", hold.Purpose, result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrStateConflict
		}
	}
	return nil
}
