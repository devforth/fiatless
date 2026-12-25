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

// A sweep behind a gas top-up (alias withdrawal) waits until the top-up confirmed, and confirmed again if a reorg took
// it, or ended unsent because the deposit already held the gas.
func ToppedUp(withdrawal string) string {
	return `(` + withdrawal + `.after_withdrawal_id IS NULL OR EXISTS (
	     SELECT 1 FROM withdrawals AS top_up
	      WHERE top_up.id = ` + withdrawal + `.after_withdrawal_id
	        AND (top_up.status = 'failed' AND top_up.failure_code = '` + GasAlreadyThereCode + `'
	             OR top_up.status = 'confirmed' AND NOT EXISTS (
	                    SELECT 1 FROM chain_transactions AS again
	                     WHERE again.id = top_up.chain_transaction_id AND again.state IN ('detected', 'confirming') OFFSET 0)
	                AND NOT ` + MayLandAgain("top_up") + `)))`
}

// The deposit key a gas top-up's destination must derive from, by the sweep that waits on the top-up, and that sweep's
// asset. The caller sets the address: the top-up's own destination.
func ToppedUpDeposit(ctx context.Context, db *gorm.DB, topUpID uuid.UUID) (DepositKey, uuid.UUID, error) {
	var deposit struct {
		WalletID       uuid.UUID `gorm:"column:wallet_id"`
		DerivationPath string    `gorm:"column:derivation_path"`
		ChainAssetID   uuid.UUID `gorm:"column:chain_asset_id"`
	}
	found := db.WithContext(ctx).Raw(`
		SELECT deposit.id AS wallet_id, wallet.derivation_path, sweep.chain_asset_id
		  FROM withdrawals AS sweep
		  JOIN deposit_wallets AS deposit ON deposit.id = sweep.source_wallet_id
		  JOIN wallets AS wallet ON wallet.id = deposit.wallet_id
		 WHERE sweep.after_withdrawal_id = ? AND sweep.kind = 'sweep'
		 LIMIT 1`, topUpID).Scan(&deposit)
	if found.Error != nil {
		return DepositKey{}, uuid.Nil, fmt.Errorf("read the deposit a gas top-up pays: %w", found.Error)
	}
	if found.RowsAffected != 1 {
		return DepositKey{}, uuid.Nil, fmt.Errorf("no sweep waits on gas top-up %s", topUpID)
	}
	return DepositKey{WalletID: deposit.WalletID, DerivationPath: deposit.DerivationPath}, deposit.ChainAssetID, nil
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
