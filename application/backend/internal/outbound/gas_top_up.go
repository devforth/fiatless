package outbound

import (
	"context"
	"fmt"
	"math/big"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A gas top-up whose deposit already holds its sweep's fee cap ends unsigned under this code; the sweep goes on.
const GasAlreadyThereCode = "gas_already_there"

// A sweep behind a gas top-up (alias withdrawal) waits until the top-up confirmed with no reorg case open on it, or
// ended unsent because the deposit already held the gas.
func ToppedUp(withdrawal string) string {
	return `(` + withdrawal + `.after_withdrawal_id IS NULL OR EXISTS (
	     SELECT 1 FROM withdrawals AS top_up
	      WHERE top_up.id = ` + withdrawal + `.after_withdrawal_id
	        AND (top_up.status = 'failed' AND top_up.failure_code = '` + GasAlreadyThereCode + `'
	             OR top_up.status = 'confirmed' AND NOT EXISTS (
	                SELECT 1 FROM outbound_canonical_reorg_cases AS reorg
	                 WHERE reorg.withdrawal_id = top_up.id AND reorg.status <> 'resolved'))))`
}

// The fee cap of the queued sweep that waits on gas top-up topUpID; false when none waits.
func WaitingSweepCap(ctx context.Context, db *gorm.DB, topUpID uuid.UUID) (*big.Int, bool, error) {
	var caps []string
	if err := db.WithContext(ctx).Raw(`
		SELECT max_fee_atomic::text FROM withdrawals
		 WHERE after_withdrawal_id = ? AND kind = 'sweep' AND status = 'queued'`, topUpID).Scan(&caps).Error; err != nil {
		return nil, false, fmt.Errorf("read the sweep a gas top-up pays for: %w", err)
	}
	if len(caps) != 1 {
		return nil, false, nil
	}
	cap, ok := new(big.Int).SetString(caps[0], 10)
	if !ok || cap.Sign() <= 0 {
		return nil, false, fmt.Errorf("the sweep a gas top-up pays for caps its fee at %q", caps[0])
	}
	return cap, true, nil
}
