package schemarules

import (
	"testing"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A customer's deposit address never moves to another wallet, not even with that wallet's own address beside it, and never
// changes at its own.
func TestADepositWalletNeverMovesToAnotherWallet(t *testing.T) {
	f := seedBalanceFixture(t, "tron", "2b6653dc", "TDepositIdentityTreasury00000001")
	customers := [2]uuid.UUID{uuid.New(), uuid.New()}
	for index, wallet := range customers {
		mustExec(t, f.db, `
			INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
			SELECT ?, 'TDepositIdentityCustomer0000000' || ?::int, meta_id, ?, 'm/44h/0h/0h/0/' || ?::int
			  FROM wallets WHERE id = ?`, wallet, index+1, index+1, index+1, f.walletID)
	}
	mustExec(t, f.db, `
		INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id, actual_address_type, address, status, requested_by)
		SELECT id, ?, id, 'identity-1', 'tron_base58', address, 'active', 'deposit identity test' FROM wallets WHERE id = ?`,
		f.blockchainID, customers[0])
	testutil.RequireRefusal(t, f.db.Exec(`
		UPDATE deposit_wallets SET wallet_id = wallets.id, address = wallets.address FROM wallets
		 WHERE deposit_wallets.id = ? AND wallets.id = ?`, customers[0], customers[1]).Error,
		"55000", "allocated deposit wallet identity is immutable", "a deposit wallet moved to another wallet")
	testutil.RequireRefusal(t, f.db.Exec(`UPDATE deposit_wallets SET address = 'TDepositIdentityStranger00000001' WHERE id = ?`,
		customers[0]).Error, "55000", "allocated deposit wallet identity is immutable", "a deposit wallet's address changed")
}
