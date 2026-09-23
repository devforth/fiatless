package xrploutbound

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Signing past the reserve is included as tecUNFUNDED_PAYMENT: the fee burns and the payout fails for good.
const reserveHeldBackCode = "treasury_reserve_insufficient"

// A native payout the observed reserve headroom, net of other payouts' holds, cannot fund; unobserved never is.
const reserveHeldBack = `EXISTS (
	SELECT 1
	  FROM chain_assets AS xrp
	  JOIN chain_signer_bindings AS treasury
	    ON treasury.blockchain_id = candidate.blockchain_id
	 WHERE xrp.id = candidate.chain_asset_id
	   AND xrp.standard = 'native'
	   AND xrpl_account_spendable_drops(candidate.blockchain_id, treasury.main_address)
	       - 1000000 * COALESCE((
	             SELECT sum(hold.amount)
	               FROM withdrawal_reservations AS hold
	              WHERE hold.blockchain_id = candidate.blockchain_id
	                AND hold.chain_asset_id = candidate.chain_asset_id
	                AND hold.status = 'active'
	                AND hold.withdrawal_id <> candidate.id), 0)
	       < 1000000 * candidate.amount + %d)`

// feeDrops is validated configuration, never input.
func reserveHeldBackFor(feeDrops int64) string {
	return fmt.Sprintf(reserveHeldBack, feeDrops)
}

// A gate, not a spend: the claim spends an attempt, so a payout the reserve cannot fund must wait unclaimed.
func (s *Store) claimFundable(
	ctx context.Context, owner string, networkIDs []uuid.UUID, leaseDuration time.Duration,
	feeDrops int64,
) (*Execution, error) {
	if feeDrops <= 0 {
		return nil, ErrInvalidStore
	}
	return s.claim(ctx, owner, networkIDs, leaseDuration, `
			          AND NOT `+reserveHeldBackFor(feeDrops))
}

// The fence under the sequence lock; the gate can race another replica's signing.
func checkNativeReserve(tx *gorm.DB, execution Execution, feeDrops int64) error {
	if execution.IsIssued() {
		return nil
	}
	var heldBack bool
	if err := tx.Raw(`SELECT `+reserveHeldBackFor(feeDrops)+`
		  FROM withdrawals AS candidate WHERE candidate.id = ?`,
		execution.Lease.WithdrawalID).Row().Scan(&heldBack); err != nil {
		return fmt.Errorf("check the XRPL treasury reserve: %w", err)
	}
	if heldBack {
		return fmt.Errorf("%w: %s cannot pay %d drops and a %d-drop fee above its reserve",
			ErrReserveUnmet, execution.SourceAddress, execution.AmountDrops, feeDrops)
	}
	return nil
}

// Names why a payout waits: an unclaimed row records nothing on its own.
func (s *Store) markReserveHeldBack(
	ctx context.Context, networkIDs []uuid.UUID, feeDrops int64,
) error {
	if err := s.db.WithContext(ctx).Exec(`
		UPDATE withdrawals AS candidate
		   SET last_error = ?, last_error_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE candidate.blockchain_id IN ?
		   AND candidate.status = 'queued'
		   AND candidate.last_error IS DISTINCT FROM ?
		   AND `+reserveHeldBackFor(feeDrops),
		reserveHeldBackCode, networkIDs, reserveHeldBackCode).Error; err != nil {
		return fmt.Errorf("record the XRPL payouts waiting on the reserve: %w", err)
	}
	return nil
}

// Lets an idle cycle skip the node entirely.
func (s *Store) hasDueWithdrawal(ctx context.Context, networkIDs []uuid.UUID) (bool, error) {
	var due bool
	if err := s.db.WithContext(ctx).Raw(`
		SELECT EXISTS (
		    SELECT 1 FROM withdrawals
		     WHERE blockchain_id IN ? AND status = 'queued'
		       AND (next_attempt_at IS NULL OR next_attempt_at <= clock_timestamp())
		       AND attempt_count < max_attempts)
	`, networkIDs).Row().Scan(&due); err != nil {
		return false, fmt.Errorf("look for a due XRPL withdrawal: %w", err)
	}
	return due, nil
}
