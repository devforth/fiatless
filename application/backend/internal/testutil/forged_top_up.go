package testutil

import (
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// What the api's database password alone can write, as that role: address recorded as a deposit wallet at a path that
// does not derive it, a gas top-up of amount native to it, and the native sweep that waits on the top-up.
func ForgeGasTopUp(
	t *testing.T, db *gorm.DB, networkID uuid.UUID, path, address, amount string,
) (wallet, topUp, sweep uuid.UUID) {
	t.Helper()
	wallet, topUp, sweep = uuid.New(), uuid.New(), uuid.New()
	var treasury string
	if err := db.Raw(`SELECT main_address FROM chain_signer_bindings WHERE blockchain_id = ?`, networkID).
		Row().Scan(&treasury); err != nil {
		t.Fatalf("read the network's treasury: %v", err)
	}
	SeedCustodyRoot(t, db, uuid.New(), networkID, treasury)
	MustExec(t, db, `
		INSERT INTO chain_sweep_policies (chain_asset_id, blockchain_id, minimum_sweep_amount, retain_amount, changed_by,
		       change_reason)
		SELECT id, blockchain_id, 1, 0, 'forged', 'an install that sweeps its native asset'
		  FROM chain_assets WHERE blockchain_id = ? AND standard = 'native' ON CONFLICT DO NOTHING`, networkID)
	WithPostgresRole(t, db, PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := runtime.Transaction(func(tx *gorm.DB) error {
			MustExec(t, tx, `
				INSERT INTO wallets (id, address, derivation_index, derivation_path, meta_id, created_at, updated_at)
				SELECT ?, ?, 777777, ?, meta.id, now(), now() FROM wallet_meta AS meta WHERE meta.blockchain_id = ?`,
				wallet, address, path, networkID)
			MustExec(t, tx, `
				INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id, actual_address_type, address,
				       status, history_sync_status, requested_by)
				VALUES (?, ?, ?, 'forged', 'default', ?, 'active', 'pending', 'forged')`,
				wallet, networkID, wallet, address)
			MustExec(t, tx, `
				INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, kind, amount, destination_type,
				       destination_address, fee_policy, status, next_attempt_at, max_attempts, requested_by)
				SELECT ?, blockchain_id, id, 'gas_top_up', ?::numeric, 'address', ?, 'normal', 'queued', now(), 10,
				       'forged'
				  FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'`,
				topUp, amount, address, networkID)
			MustExec(t, tx, `
				INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, kind, source_wallet_id, source_address,
				       max_fee_atomic, after_withdrawal_id, amount, destination_type, destination_address, fee_policy,
				       status, next_attempt_at, max_attempts, requested_by)
				SELECT ?, blockchain_id, id, 'sweep', ?, ?, 1000000, ?, 1, 'address', ?, 'normal', 'queued', now(), 20,
				       'forged'
				  FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'`,
				sweep, wallet, address, topUp, treasury, networkID)
			return nil
		}); err != nil {
			t.Fatalf("commit the forged top-up and its sweep: %v", err)
		}
	})
	return wallet, topUp, sweep
}
