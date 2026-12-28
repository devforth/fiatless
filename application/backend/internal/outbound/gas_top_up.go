package outbound

import (
	"context"
	"fmt"
	"math/big"

	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"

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

// FreeCoin is what of the coin an address shows its token's transfer may burn: the node's, no more than the ledger
// confirmed there, less what its open holds own. confirmed is nil with HOLD_PAYMENTS off: then no payment waits for a
// confirmation to be held, and those held before still wait.
func FreeCoin(node, confirmed, held *big.Int) *big.Int {
	free := new(big.Int).Set(node)
	if confirmed != nil && confirmed.Cmp(free) < 0 {
		free.Set(confirmed)
	}
	if held != nil {
		free.Sub(free, held)
	}
	if free.Sign() < 0 {
		free.SetInt64(0)
	}
	return free
}

// GasThere says whether node, the coin the deposit of gas top-up topUpID shows, covers fee, its waiting sweep's cap,
// with coin nobody waits for: a payment may have landed there since the plan. spelled writes an address as the lane's
// family compares it.
func GasThere(
	ctx context.Context, db *gorm.DB, topUpID uuid.UUID, node, fee *big.Int, spelled func(string) string,
) (bool, error) {
	if node.Cmp(fee) < 0 {
		return false, nil
	}
	var coin struct {
		Confirmed string `gorm:"column:confirmed"`
		Held      string `gorm:"column:held"`
	}
	found := db.WithContext(ctx).Raw(`
		SELECT trunc(money.confirmed * power(10::numeric, coin.decimals))::text AS confirmed,
		       trunc(COALESCE((SELECT sum(held.amount) FROM `+sqlfrag.OpenHolds("topped.deposit_wallet_id")+`
		                          AND held.chain_asset_id = coin.id), 0) * power(10::numeric, coin.decimals))::text AS held
		  FROM (SELECT deposit.id AS deposit_wallet_id, deposit.wallet_id, deposit.address, deposit.blockchain_id
		          FROM withdrawals AS sweep JOIN deposit_wallets AS deposit ON deposit.id = sweep.source_wallet_id
		         WHERE sweep.after_withdrawal_id = ? AND sweep.kind = 'sweep' AND sweep.status = 'queued' LIMIT 1) AS topped
		  JOIN chain_assets AS coin ON coin.blockchain_id = topped.blockchain_id AND coin.standard = 'native'
		 CROSS JOIN LATERAL (`+sqlfrag.ConfirmedMoney("topped", "coin.id", "TRUE", sqlfrag.AnyPosition, spelled)+`) AS money`,
		topUpID).Scan(&coin)
	if found.Error != nil {
		return false, fmt.Errorf("read whose coin a gas top-up's deposit holds: %w", found.Error)
	}
	if found.RowsAffected != 1 {
		return false, nil
	}
	confirmed, ok := new(big.Int).SetString(coin.Confirmed, 10)
	held, also := new(big.Int).SetString(coin.Held, 10)
	if !ok || !also {
		return false, fmt.Errorf("a gas top-up's deposit holds %q confirmed and %q held, not atomic amounts", coin.Confirmed, coin.Held)
	}
	if !HoldPayments.Load() {
		confirmed = nil
	}
	return FreeCoin(node, confirmed, held).Cmp(fee) >= 0, nil
}
