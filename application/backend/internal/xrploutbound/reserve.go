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

// A payout whose XRP (fee, and amount if native) the observed headroom net of others' XRP holds cannot fund; unobserved never is.
const reserveHeldBack = `EXISTS (
	SELECT 1
	  FROM chain_assets AS asset
	  JOIN chain_signer_bindings AS treasury
	    ON treasury.blockchain_id = candidate.blockchain_id
	 WHERE asset.id = candidate.chain_asset_id
	   AND xrpl_account_spendable_drops(candidate.blockchain_id, treasury.main_address)
	       - 1000000 * COALESCE((
	             SELECT sum(hold.amount)
	               FROM withdrawal_reservations AS hold
	               JOIN chain_assets AS xrp
	                 ON xrp.id = hold.chain_asset_id AND xrp.standard = 'native'
	               JOIN withdrawals AS holder ON holder.id = hold.withdrawal_id
	              WHERE hold.blockchain_id = candidate.blockchain_id
	                AND hold.status = 'active'
	                AND hold.withdrawal_id <> candidate.id
	                -- a rejected send requeues with its holds; provably absent, they never spend
	                AND NOT (holder.status = 'queued' AND
	                         xrpl_signed_send_is_provably_absent(holder.id, holder.blockchain_id))), 0)
	       < CASE WHEN asset.standard = 'native' THEN 1000000 * candidate.amount ELSE 0 END + %d)`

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
func checkReserve(tx *gorm.DB, execution Execution, feeDrops int64) error {
	var heldBack bool
	if err := tx.Raw(`SELECT `+reserveHeldBackFor(feeDrops)+`
		  FROM withdrawals AS candidate WHERE candidate.id = ?`,
		execution.Lease.WithdrawalID).Row().Scan(&heldBack); err != nil {
		return fmt.Errorf("check the XRPL treasury reserve: %w", err)
	}
	if heldBack {
		return fmt.Errorf("%w: %s cannot fund this payout and a %d-drop fee above its reserve",
			ErrReserveUnmet, execution.SourceAddress, feeDrops)
	}
	return nil
}

// Names why a payout waits: an unclaimed row records nothing on its own. Unfunded, every one waits.
func (s *Store) markReserveHeldBack(
	ctx context.Context, networkIDs []uuid.UUID, feeDrops int64, unfunded bool,
) error {
	if err := s.db.WithContext(ctx).Exec(`
		UPDATE withdrawals AS candidate
		   SET last_error = ?, last_error_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE candidate.blockchain_id IN ?
		   AND candidate.status = 'queued'
		   AND candidate.last_error IS DISTINCT FROM ?
		   AND (? OR `+reserveHeldBackFor(feeDrops)+`)`,
		reserveHeldBackCode, networkIDs, reserveHeldBackCode, unfunded).Error; err != nil {
		return fmt.Errorf("record the XRPL payouts waiting on the reserve: %w", err)
	}
	return nil
}

// An idle cycle skips the node unless /api/v1/balances would read a missing or stale reserve.
func (s *Store) needsTreasuryRead(
	ctx context.Context, networkIDs []uuid.UUID, treasury string,
) (bool, error) {
	var needed bool
	if err := s.db.WithContext(ctx).Raw(`
		SELECT EXISTS (
		           SELECT 1 FROM withdrawals
		            WHERE blockchain_id IN ? AND status = 'queued'
		              AND (next_attempt_at IS NULL OR next_attempt_at <= clock_timestamp())
		              AND attempt_count < max_attempts)
		    OR (SELECT count(*) FROM xrpl_account_reserves
		         WHERE blockchain_id IN ? AND account_address = ?
		           AND observed_at > clock_timestamp() - interval '10 minutes') < ?
	`, networkIDs, networkIDs, treasury, len(networkIDs)).Row().Scan(&needed); err != nil {
		return false, fmt.Errorf("decide whether the XRPL lane needs the node: %w", err)
	}
	return needed, nil
}
