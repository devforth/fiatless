package bitcoinoutbound

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// ErrNothingToPark is the ordinary idle outcome.
var ErrNothingToPark = errors.New("no Bitcoin withdrawal needs operator attention")

// The three reasons a signed Bitcoin withdrawal can stop moving, and there are
// exactly three because a signed Bitcoin transaction never expires:
//
//   - its transaction is on chain — AdoptLandedTransaction finishes it;
//   - its coins were spent by something else, which makes its transaction
//     impossible forever;
//   - neither, and the retries ran out.
//
// The first is automatic. The other two end here, and neither releases anything.
const (
	// codeSignedAttemptsExhausted: the retries ran out while the transaction is
	// still perfectly capable of confirming. Nothing about running out of
	// attempts makes those bytes invalid.
	codeSignedAttemptsExhausted = "bitcoin_signed_attempts_exhausted"
	// codeSignedCoinsSpentElsewhere: a transaction this system did not sign took
	// the reserved outpoints. The signed transaction can now never confirm, but
	// where the money went is not a question this lane can answer.
	codeSignedCoinsSpentElsewhere = "bitcoin_signed_coins_spent_elsewhere"
)

// ParkUnresolvableSigning fences one Bitcoin withdrawal that has signed a
// transaction and has no automated way forward.
//
// # Why parking is the ONLY third option
//
// A signed Bitcoin transaction has no expiration. Its bytes stay valid for as
// long as its inputs are unspent — years, if nobody spends them — so no amount
// of waiting, no attempt counter and no lease expiry is evidence that it will
// not confirm. Releasing a hold on any of those grounds would credit the project
// for money that can still leave at any moment, and migration 42 refuses to
// release the coin reservation for exactly the same reason.
//
// So this releases NOTHING. Both ledger holds stay active, the coin reservation
// stays where it is, and the withdrawal keeps its status. What it adds is the
// one thing that was missing: a durable, operator-visible case saying this row
// is stuck and why. Before it, an exhausted withdrawal was indistinguishable
// from a withdrawal simply waiting its turn.
//
// Resolution is a human's, by construction: migration 8 requires an audit event
// to move a case out of operator_attention, so no worker can quietly close one.
func (s *Store) ParkUnresolvableSigning(
	ctx context.Context, networkIDs []uuid.UUID, owner string,
) (uuid.UUID, error) {
	if s == nil || s.db == nil || ctx == nil || len(networkIDs) == 0 || owner == "" {
		return uuid.Nil, ErrInvalidStore
	}
	caseID := uuid.New()
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row struct {
			WithdrawalID uuid.UUID `gorm:"column:withdrawal_id"`
			ProjectID    uuid.UUID `gorm:"column:project_id"`
			BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
			Status       string    `gorm:"column:status"`
			IntentID     uuid.UUID `gorm:"column:intent_id"`
			CoinsGone    bool      `gorm:"column:coins_gone"`
		}
		result := tx.Raw(`
			SELECT withdrawal.id AS withdrawal_id, withdrawal.project_id,
			       withdrawal.blockchain_id, withdrawal.status,
			       intent.id AS intent_id,
			       NOT EXISTS (
			           SELECT 1 FROM bitcoin_utxo_reservations AS coins
			            WHERE coins.withdrawal_id = withdrawal.id
			              AND coins.status = 'active'
			       ) AS coins_gone
			  FROM withdrawals AS withdrawal
			  JOIN chain_runtime_identities AS runtime
			    ON runtime.blockchain_id = withdrawal.blockchain_id
			   AND runtime.namespace = 'bip122'
			   AND runtime.activated_at <= clock_timestamp()
			  -- Only a withdrawal that actually signed something. One that never
			  -- reached an intent has no bytes on any network and no coins held,
			  -- and is an ordinary retry rather than an incident.
			  JOIN LATERAL (
			      SELECT signed.id
			        FROM signed_transaction_intents AS signed
			       WHERE signed.withdrawal_id = withdrawal.id
			         AND signed.blockchain_id = withdrawal.blockchain_id
			         AND signed.protocol = 'bitcoin'
			       ORDER BY signed.signing_generation DESC
			       LIMIT 1
			  ) AS intent ON TRUE
			 WHERE withdrawal.blockchain_id IN ?
			   AND withdrawal.status IN ('queued', 'broadcast')
			   -- Money is still held against it. Once settlement has converted the
			   -- holds into postings there is nothing left to fence.
			   AND EXISTS (
			       SELECT 1 FROM withdrawal_reservations AS hold
			        WHERE hold.withdrawal_id = withdrawal.id AND hold.status = 'active'
			   )
			   -- Adoption's case, not this one. If any transaction this withdrawal
			   -- signed is on chain the lane finishes it automatically, and parking
			   -- it would call a completed payment an incident.
			   AND NOT EXISTS (
			       SELECT 1
			         FROM bitcoin_transaction_intents AS signed
			         JOIN chain_transactions AS landed
			           ON landed.blockchain_id = signed.blockchain_id
			          AND landed.tx_hash = signed.txid
			          AND landed.state <> 'reverted'
			        WHERE signed.withdrawal_id = withdrawal.id
			          AND signed.blockchain_id = withdrawal.blockchain_id
			   )
			   AND NOT EXISTS (
			       SELECT 1 FROM outbound_reconciliation_cases AS parked
			        WHERE parked.withdrawal_id = withdrawal.id
			          AND parked.status NOT IN ('resolved', 'cancelled')
			   )
			   AND (
			       -- The retries ran out ...
			       withdrawal.attempt_count >= withdrawal.max_attempts
			       -- ... or the coins are gone to a spend that is not ours, which
			       -- makes the signed transaction impossible and a re-signing
			       -- unrepresentable: migration 42 refuses a second intent over
			       -- different coins.
			       OR NOT EXISTS (
			           SELECT 1 FROM bitcoin_utxo_reservations AS coins
			            WHERE coins.withdrawal_id = withdrawal.id
			              AND coins.status = 'active'
			       )
			   )
			 ORDER BY withdrawal.created_at, withdrawal.id
			 LIMIT 1
			   FOR UPDATE OF withdrawal SKIP LOCKED
		`, networkIDs).Scan(&row)
		if result.Error != nil {
			return fmt.Errorf("find a Bitcoin withdrawal to fence: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrNothingToPark
		}

		reason := codeSignedAttemptsExhausted
		if row.CoinsGone {
			reason = codeSignedCoinsSpentElsewhere
		}

		created := tx.Exec(`
			INSERT INTO outbound_reconciliation_cases (
				id, project_id, blockchain_id, withdrawal_id,
				signed_transaction_intent_id, reason_code, status, created_by)
			VALUES (?, ?, ?, ?, ?, ?, 'pending', ?)
			ON CONFLICT DO NOTHING
		`, caseID, row.ProjectID, row.BlockchainID, row.WithdrawalID,
			row.IntentID, reason, owner)
		if created.Error != nil {
			return fmt.Errorf("open the Bitcoin operator case: %w", created.Error)
		}
		if created.RowsAffected != 1 {
			return ErrNothingToPark
		}

		// Straight to operator_attention. There is no automated reconciliation to
		// run: every question this case could ask has already been answered by the
		// query above, and the remaining decision — rebroadcast, wait, or write the
		// payment off — is not one a worker may take.
		parked := tx.Exec(`
			UPDATE outbound_reconciliation_cases
			   SET status = 'operator_attention', next_attempt_at = NULL,
			       attention_reason_code = ?, attention_requested_at = clock_timestamp(),
			       last_safe_error_code = ?, last_error_at = clock_timestamp(),
			       updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'pending'
		`, reason, reason, caseID)
		if parked.Error != nil {
			return fmt.Errorf("fence the Bitcoin operator case: %w", parked.Error)
		}
		if parked.RowsAffected != 1 {
			return ErrStateConflict
		}

		// The withdrawal itself carries the code too. The case is where an
		// operator works, but the withdrawal is where they look first, and a row
		// that says nothing looks exactly like one that is merely waiting.
		flagged := tx.Exec(`
			UPDATE withdrawals
			   SET last_error = ?, last_error_at = clock_timestamp(),
			       updated_at = clock_timestamp()
			 WHERE id = ? AND status = ?
		`, reason, row.WithdrawalID, row.Status)
		if flagged.Error != nil {
			return fmt.Errorf("record the Bitcoin attention code: %w", flagged.Error)
		}
		if flagged.RowsAffected != 1 {
			return ErrStateConflict
		}
		return nil
	})
	if err != nil {
		return uuid.Nil, err
	}
	return caseID, nil
}
