package outbound

import (
	"fmt"

	"github.com/devforth/fiatless/application/backend/internal/ledger"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A restored payout an operator matched to a transfer its lane never signed (recovery-match-payout). The door has
// claimed it; this holds, links and settles it on that transaction as the lane would have, and signs nothing: the
// principal, the fee, and the rent a token payout's transfer charged (a Solana account it opened).
func SettleRecovered(tx *gorm.DB, lease Lease, transactionID uuid.UUID) error {
	var landed struct {
		TxHash    string    `gorm:"column:tx_hash"`
		Fee       string    `gorm:"column:fee"`
		Rent      string    `gorm:"column:rent"`
		Amount    string    `gorm:"column:amount"`
		Native    uuid.UUID `gorm:"column:native_asset_id"`
		Succeeded bool      `gorm:"column:succeeded"`
		Receipt   bool      `gorm:"column:receipt_succeeded"`
	}
	found := tx.Raw(`
		SELECT landed.tx_hash, landed.fee::text AS fee, withdrawal.amount::text AS amount,
		       CASE WHEN withdrawal.chain_asset_id = native.id THEN 0
		            ELSE public.withdrawal_rent_charged(withdrawal.id, landed.id) END::text AS rent,
		       native.id AS native_asset_id,
		       COALESCE(public.withdrawal_transaction_outcome(withdrawal.id, landed.id), FALSE) AS succeeded,
		       COALESCE(landed.succeeded, FALSE) AS receipt_succeeded
		  FROM withdrawals AS withdrawal
		  JOIN chain_transactions AS landed
		    ON landed.id = ? AND landed.blockchain_id = withdrawal.blockchain_id
		  JOIN blockchains AS network ON network.id = withdrawal.blockchain_id
		  JOIN chains AS chain ON chain.id = network.chain_id
		  JOIN chain_assets AS native
		    ON native.blockchain_id = withdrawal.blockchain_id AND native.coin_id = chain.native_coin_id
		   AND native.standard = 'native'
		 WHERE withdrawal.id = ? AND withdrawal.status = 'signing' AND withdrawal.lease_fencing_token = ?
		   AND withdrawal.kind = 'payout'
		   AND landed.state = 'confirmed' AND landed.fee IS NOT NULL`,
		transactionID, lease.WithdrawalID, lease.FencingToken).Scan(&landed)
	if found.Error != nil {
		return fmt.Errorf("read the recovered payout's transaction: %w", found.Error)
	}
	// Only a transfer that delivered the payout settles it here: this door never fails one.
	if found.RowsAffected != 1 || !landed.Succeeded {
		return ErrStateConflict
	}
	principal, err := ledger.ParseExactAmount(landed.Amount)
	if err != nil {
		return fmt.Errorf("invalid recovered payout amount %q", landed.Amount)
	}
	fee, err := ledger.ParseExactAmount(landed.Fee)
	if err != nil {
		return fmt.Errorf("invalid recovered transaction fee %q", landed.Fee)
	}
	rent, err := ledger.ParseExactAmount(landed.Rent)
	if err != nil || rent.Coefficient().Sign() < 0 {
		return fmt.Errorf("invalid recovered transaction rent %q", landed.Rent)
	}
	accounts, err := LockAccounts(tx, lease, landed.Native)
	if err != nil {
		return err
	}
	principalHold, feeHold, err := HoldsFor(accounts, lease, principal, landed.Native, fee)
	if err != nil {
		return err
	}
	s := &Store{db: tx, lane: Lane{Name: "recovered"}}
	if err := s.insertLedgerHold(tx, lease, uuid.New(), principalHold); err != nil {
		return err
	}
	// A free transfer (Tron's bandwidth) charged nothing: the ledger refuses a zero hold.
	if !fee.IsZero() {
		if err := s.insertLedgerHold(tx, lease, uuid.New(), feeHold); err != nil {
			return err
		}
	}
	if !rent.IsZero() {
		if err := s.insertLedgerHold(tx, lease, uuid.New(), Hold{
			Purpose: "account_rent", AccountID: feeHold.AccountID, AssetID: landed.Native, Amount: rent,
		}); err != nil {
			return err
		}
	}
	now, err := DatabaseTime(tx)
	if err != nil {
		return err
	}
	broadcast := tx.Exec(`
		UPDATE withdrawals
		   SET status = 'broadcast', tx_hash = ?, broadcast_at = ?,
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL, updated_at = ?
		 WHERE id = ? AND status = 'signing' AND lease_fencing_token = ?`,
		landed.TxHash, now, now, lease.WithdrawalID, lease.FencingToken)
	if broadcast.Error != nil {
		return fmt.Errorf("record the recovered payout's transaction: %w", broadcast.Error)
	}
	if broadcast.RowsAffected != 1 {
		return ErrStateConflict
	}
	// Link before posting: the posting validator reads the tx through withdrawal.chain_transaction_id.
	if err := LinkWithdrawalLedgerRole(tx, s.lane.Name, lease.WithdrawalID, transactionID, lease.BlockchainID,
		now); err != nil {
		return err
	}
	linked := tx.Exec(`
		UPDATE withdrawals SET status = 'confirming', chain_transaction_id = ?, updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'broadcast'`, transactionID, lease.WithdrawalID)
	if linked.Error != nil {
		return fmt.Errorf("link the recovered payout: %w", linked.Error)
	}
	if linked.RowsAffected != 1 {
		return ErrStateConflict
	}
	candidate := settlementCandidate{
		WithdrawalID: lease.WithdrawalID, BlockchainID: lease.BlockchainID, TransactionID: transactionID,
		TxHash: landed.TxHash, FeeText: landed.Fee, Succeeded: landed.Succeeded, ReceiptSucceeded: landed.Receipt,
	}
	if err := s.settleHolds(tx, candidate, lease.Owner, now); err != nil {
		return err
	}
	return s.finishWithdrawal(tx, candidate, "", now)
}
