package xrploutbound

import (
	"testing"

	"github.com/google/uuid"
)

// XRPL pays XRP alone: a payment's drops would pay 5 issued tokens as 5 XRP.
func TestAPayoutOfAnIssuedAssetSignsNothing(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	issued, account, audit := uuid.New(), uuid.New(), uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_assets (id, blockchain_id, coin_id, asset_key, standard, amount_model, decimals, identity,
			registered_revision, state, withdraw_enabled, verified_position)
		SELECT ?, blockchain_id, coin_id, 'xrpl:issued:USD', 'xrpl_issued', 'atomic_integer', 6, '{}'::jsonb,
		       registered_revision, 'active', true, 0
		  FROM chain_assets WHERE id = ?`, issued, f.assetID)
	mustExec(t, f.db, `
		INSERT INTO ledger_accounts (id, blockchain_id, chain_asset_id, status) VALUES (?, ?, ?, 'active')`,
		account, f.blockchainID, issued)
	mustExec(t, f.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
		VALUES (?, 'system', 'xrpl-test', 'xrpl.balance.seed', 'ledger_account', ?, '{}'::jsonb, now())`,
		audit, account.String())
	mustExec(t, f.db, `
		INSERT INTO ledger_postings (id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount, role,
			source_type, audit_event_id, created_by, effective_at)
		VALUES (gen_random_uuid(), ?, ?, ?, 'credit', 100, 'adjustment', 'operator_adjustment', ?, 'xrpl-test', now())`,
		account, f.blockchainID, issued, audit)
	mustExec(t, f.db, `
		INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, amount, destination_type, destination_address,
			fee_policy, status, next_attempt_at, requested_by, external_id)
		VALUES (gen_random_uuid(), ?, ?, 5, 'address', ?, 'normal', 'queued', now(), 'xrpl-test', 'issued')`,
		f.blockchainID, issued, destinationAddress)
	mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = now() + interval '1 hour' WHERE id = ?`, f.withdrawalID)

	fake, node := startFakeRippled(t)
	err := f.runOnce(t, node)
	if signed := f.scalar(t, `SELECT count(*)::text FROM signed_transaction_intents`); signed != "0" || fake.sent() != 0 {
		t.Fatalf("a payout of an issued asset signed %s transactions and sent %d (the cycle answered %v), want none",
			signed, fake.sent(), err)
	}
}
