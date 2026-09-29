package outbound

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The code EVM's unsigned-claim recovery writes too: nothing was signed, so nothing reached a network.
const StrandedClaimCode = "unsigned_claim_lease_expired"

// A claim whose worker died before signing: only queued rows are claimed or reaped, and the fence keeps it
// from every other owner. A claim with an intent at its fence belongs to adoption or the absence proof.
func (s *Store) RequeueStrandedClaims(ctx context.Context, networkIDs []uuid.UUID) error {
	if s == nil || s.db == nil || ctx == nil || len(networkIDs) == 0 {
		return ErrInvalidStore
	}
	err := s.transaction(ctx, func(tx *gorm.DB) error {
		// SKIP LOCKED passes a signing that still holds its row, however late it commits.
		var expired []uuid.UUID
		if err := tx.Raw(`
			SELECT id FROM withdrawals
			 WHERE blockchain_id IN ? AND status = 'signing' AND lease_expires_at <= clock_timestamp()
			   FOR UPDATE SKIP LOCKED
		`, networkIDs).Scan(&expired).Error; err != nil || len(expired) == 0 {
			return err
		}
		// A later statement's snapshot: it sees an intent committed after the one above began.
		return tx.Exec(`
			UPDATE withdrawals AS stranded
			   SET status = 'queued', next_attempt_at = clock_timestamp(),
			       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
			       last_error = ?, last_error_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE stranded.id IN ?
			   AND NOT EXISTS (
			       SELECT 1 FROM signed_transaction_intents AS intent
			        WHERE intent.withdrawal_id = stranded.id
			          AND intent.withdrawal_fencing_token = stranded.lease_fencing_token)
		`, StrandedClaimCode, expired).Error
	})
	if err != nil {
		return fmt.Errorf("requeue the stranded %s claims: %w", s.lane.Name, err)
	}
	return nil
}
