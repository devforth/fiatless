package solanaoutbound

import (
	"context"
	"errors"
	"fmt"
	"time"

	"fiatless/internal/outbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The treasury pays every fee, so a payout that leaves it rent-paying fails even when it moves only tokens.
var ErrTreasuryRentFloor = errors.New("Solana treasury would fall below its rent-exempt minimum")

const treasuryHeldBackCode = "treasury_rent_exempt_minimum_insufficient"

// A payout the node's balance, net of other payouts' and consolidations' holds, cannot fund above the floor.
// ponytail: token payouts always count the ~0.002 SOL account rent; gate on the looked-up rent if that ever blocks one.
func treasuryHeldBack(treasury TreasuryBalance, feeLamports int64) string {
	return fmt.Sprintf(`EXISTS (
	SELECT 1
	  FROM chain_assets AS asset
	 WHERE asset.id = candidate.chain_asset_id
	   AND %d::numeric - %d - %d
	       - CASE WHEN asset.standard = 'native' THEN 1000000000 * candidate.amount ELSE %d END
	       - 1000000000 * COALESCE((
	             SELECT sum(hold.amount)
	               FROM withdrawal_reservations AS hold
	               JOIN chain_assets AS sol
	                 ON sol.id = hold.chain_asset_id AND sol.standard = 'native'
	              WHERE hold.blockchain_id = candidate.blockchain_id
	                AND hold.status = 'active'
	                AND hold.withdrawal_id <> candidate.id), 0)
	       -- the treasury pays the fee of every consolidation, and the first SPL sweep of a mint its token account
	       - 1000000000 * COALESCE((
	             SELECT sum(sweep.amount)
	               FROM evm_sweep_fee_reservations AS sweep
	              WHERE sweep.blockchain_id = candidate.blockchain_id
	                AND sweep.status = 'active'), 0)
	       < 0)`,
		treasury.Lamports, treasury.RentExemptLamports, feeLamports,
		treasury.TokenAccountRentLamports)
}

// A gate, not a spend: the claim spends an attempt, so a payout the treasury cannot fund must wait unclaimed.
func (s *Store) claimFundable(
	ctx context.Context, owner string, networkIDs []uuid.UUID, leaseDuration time.Duration,
	treasury TreasuryBalance, feeLamports int64,
) (*Execution, error) {
	if feeLamports <= 0 {
		return nil, ErrInvalidStore
	}
	return s.claim(ctx, owner, networkIDs, leaseDuration, outbound.ClaimOptions{
		ParkUnloadable: true,
		CandidateFilter: `
			          AND NOT ` + treasuryHeldBack(treasury, feeLamports),
	})
}

// The fence under the native account lock every Solana signing takes; the gate can race a replica.
func checkTreasuryFloor(
	tx *gorm.DB, lease Lease, treasury TreasuryBalance, feeLamports int64,
) error {
	var heldBack bool
	if err := tx.Raw(`SELECT `+treasuryHeldBack(treasury, feeLamports)+`
		  FROM withdrawals AS candidate WHERE candidate.id = ?`,
		lease.WithdrawalID).Row().Scan(&heldBack); err != nil {
		return fmt.Errorf("check the Solana treasury's rent-exempt minimum: %w", err)
	}
	if heldBack {
		return fmt.Errorf("%w: %d lamports cannot fund this payout above the %d-lamport minimum",
			ErrTreasuryRentFloor, treasury.Lamports, treasury.RentExemptLamports)
	}
	return nil
}

// Names why a payout waits: an unclaimed row records nothing on its own.
func (s *Store) markTreasuryHeldBack(
	ctx context.Context, networkIDs []uuid.UUID, treasury TreasuryBalance, feeLamports int64,
) error {
	if err := s.db.WithContext(ctx).Exec(`
		UPDATE withdrawals AS candidate
		   SET last_error = ?, last_error_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE candidate.blockchain_id IN ?
		   AND candidate.status = 'queued'
		   AND candidate.last_error IS DISTINCT FROM ?
		   AND `+treasuryHeldBack(treasury, feeLamports),
		treasuryHeldBackCode, networkIDs, treasuryHeldBackCode).Error; err != nil {
		return fmt.Errorf("record the Solana payouts waiting on the treasury: %w", err)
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
		return false, fmt.Errorf("look for a due Solana withdrawal: %w", err)
	}
	return due, nil
}
