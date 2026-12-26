package bitcoinoutbound

import (
	"context"
	"errors"
	"fmt"

	"github.com/devforth/fiatless/application/backend/internal/outbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var ErrNothingToPark = errors.New("no Bitcoin withdrawal needs operator attention")

// A signed Bitcoin tx never expires, so neither code releases anything.
const (
	// Retries ran out; the transaction can still confirm.
	codeSignedAttemptsExhausted   = "bitcoin_signed_attempts_exhausted"
	codeSignedCoinsSpentElsewhere = "bitcoin_signed_coins_spent_elsewhere"
)

// Releases nothing: neither time nor an attempt count proves a no-send.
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
			BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
			Status       string    `gorm:"column:status"`
			IntentID     uuid.UUID `gorm:"column:intent_id"`
			CoinsGone    bool      `gorm:"column:coins_gone"`
		}
		result := tx.Raw(`
			SELECT withdrawal.id AS withdrawal_id,
			       withdrawal.blockchain_id, withdrawal.status,
			       intent.id AS intent_id,
			       NOT EXISTS (
			           SELECT 1 FROM bitcoin_utxo_reservations AS coins
			            WHERE coins.withdrawal_id = withdrawal.id
			              AND coins.status = 'active'
			       ) OR public.bitcoin_payout_coin_spender(withdrawal.id, withdrawal.blockchain_id, FALSE) IS NOT NULL
			         OR public.bitcoin_payout_coin_spender(withdrawal.id, withdrawal.blockchain_id, TRUE) IS NOT NULL
			         AS coins_gone
			  FROM withdrawals AS withdrawal
			  JOIN chain_runtime_identities AS runtime
			    ON runtime.blockchain_id = withdrawal.blockchain_id
			   AND runtime.namespace = 'bip122'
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
			   -- An older release closed cases by hand and left the payout open: it would head every pass.
			   AND NOT EXISTS (
			       SELECT 1 FROM outbound_reconciliation_cases AS ruled
			        WHERE ruled.signed_transaction_intent_id = intent.id
			          AND ruled.status IN ('resolved', 'cancelled')
			   )
			   AND (
			       -- The retries ran out ...
			       withdrawal.attempt_count >= withdrawal.max_attempts
			       -- ... or the coins are gone to a spend that is not ours, which
			       -- makes the signed transaction impossible and a re-signing
			       -- unrepresentable: the schema refuses a second intent over
			       -- different coins.
			       OR NOT EXISTS (
			           SELECT 1 FROM bitcoin_utxo_reservations AS coins
			            WHERE coins.withdrawal_id = withdrawal.id
			              AND coins.status = 'active'
			       )
			       -- ... or one of them is, while the rest stay held, or another transaction paid it with one.
			       OR public.bitcoin_payout_coin_spender(withdrawal.id, withdrawal.blockchain_id, FALSE) IS NOT NULL
			       OR public.bitcoin_payout_coin_spender(withdrawal.id, withdrawal.blockchain_id, TRUE) IS NOT NULL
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
				id, blockchain_id, withdrawal_id,
				signed_transaction_intent_id, reason_code, status, created_by)
			VALUES (?, ?, ?, ?, ?, 'pending', ?)
			ON CONFLICT DO NOTHING
		`, caseID, row.BlockchainID, row.WithdrawalID,
			row.IntentID, reason, owner)
		if created.Error != nil {
			return fmt.Errorf("open the Bitcoin operator case: %w", created.Error)
		}
		if created.RowsAffected != 1 {
			return ErrNothingToPark
		}

		parked := outbound.ParkNewCase(tx, caseID, reason)
		if parked.Error != nil {
			return fmt.Errorf("fence the Bitcoin operator case: %w", parked.Error)
		}
		if parked.RowsAffected != 1 {
			return ErrStateConflict
		}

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
