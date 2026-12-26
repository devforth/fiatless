package testutil

import (
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// SeedChargedPrincipal writes what a settlement leaves of a payout's principal, its debit and its consumed hold, for a
// fixture that ends the payout by hand: the database confirms no payout the ledger was never charged for.
func SeedChargedPrincipal(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) {
	t.Helper()
	names := map[string]any{"posting": uuid.New(), "payout": withdrawalID}
	MustExec(t, db, `
		INSERT INTO ledger_accounts (id, blockchain_id, chain_asset_id)
		SELECT gen_random_uuid(), blockchain_id, chain_asset_id FROM withdrawals WHERE id = @payout
		ON CONFLICT (chain_asset_id) DO NOTHING`, names)
	// The fixture's transaction moved nothing the posting's own check could read: that check alone is off.
	const guard = " TRIGGER ledger_postings_reference_guard"
	if err := db.Transaction(func(tx *gorm.DB) error {
		MustExec(t, tx, "ALTER TABLE ledger_postings DISABLE"+guard)
		MustExec(t, tx, `
			INSERT INTO ledger_postings (id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount, role,
			       source_type, withdrawal_id, created_by, effective_at)
			SELECT @posting, account.id, payout.blockchain_id, payout.chain_asset_id, 'debit', payout.amount, 'principal',
			       'withdrawal_settlement', payout.id, 'test', now()
			  FROM withdrawals AS payout
			  JOIN ledger_accounts AS account ON account.chain_asset_id = payout.chain_asset_id
			 WHERE payout.id = @payout`, names)
		return tx.Exec("ALTER TABLE ledger_postings ENABLE" + guard).Error
	}); err != nil {
		t.Fatalf("charge the payout's principal: %v", err)
	}
	WithTriggersDisabled(t, db, "withdrawal_reservations", func(tx *gorm.DB) {
		MustExec(t, tx, `
			INSERT INTO withdrawal_reservations (id, withdrawal_id, ledger_account_id, blockchain_id, chain_asset_id, purpose,
			       amount, status, withdrawal_fencing_token, reservation_token, reserved_by, settlement_posting_id, terminal_at)
			SELECT gen_random_uuid(), withdrawal_id, ledger_account_id, blockchain_id, chain_asset_id, role, amount,
			       'consumed', 1, gen_random_uuid(), 'test', id, now()
			  FROM ledger_postings WHERE id = @posting`, names)
	})
}
