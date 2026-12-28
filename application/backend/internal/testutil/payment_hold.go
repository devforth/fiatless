package testutil

import (
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// SeedCustomerPayment is a stranger's payment of the asset to the customer address, confirmed in the network's newest
// block, posted and told: it owes the worker nothing. Returns its transaction.
func SeedCustomerPayment(t *testing.T, db *gorm.DB, depositWallet, asset uuid.UUID, amount string) uuid.UUID {
	t.Helper()
	names := map[string]any{"payment": uuid.New(), "event": uuid.New(), "deposit": depositWallet, "asset": asset,
		"amount": amount}
	MustExec(t, db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state, succeeded,
			effective_policy_id, effective_policy_version, required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at, confirmation_calculated_at, scanner_stale,
			created_at, updated_at)
		SELECT @payment, block.blockchain_id, CASE identity.namespace WHEN 'eip155' THEN '0x' ELSE '' END ||
		       encode(sha256(CAST(CAST(@payment AS text) AS bytea)), 'hex'), block.id, block.position, block.block_hash, 'confirmed', true,
		       policy.id, policy.version, policy.required_confirmation_count, policy.required_confirmation_count, 0, 100,
		       now(), now(), false, now(), now()
		  FROM deposit_wallets AS deposit
		  JOIN chain_blocks AS block ON block.blockchain_id = deposit.blockchain_id AND block.status = 'canonical'
		  JOIN chain_runtime_identities AS identity ON identity.blockchain_id = deposit.blockchain_id
		  JOIN confirmation_policy_heads AS head ON head.blockchain_id = deposit.blockchain_id
		  JOIN confirmation_policies AS policy ON policy.id = head.policy_id
		 WHERE deposit.id = @deposit
		 ORDER BY block.position DESC
		 LIMIT 1`, names)
	MustExec(t, db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id, event_key, tx_id, event_kind,
			source, status, finality, allowlist_revision, event_time, created_at, updated_at)
		SELECT @event, blockchain_id, inclusion_block_id, inclusion_position, inclusion_block_hash, id, 'payment:' || id,
		       tx_hash, 'transfer', 'node', 'canonical', 'finalized', 1, now(), now(), now()
		  FROM chain_transactions WHERE id = @payment`, names)
	MustExec(t, db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, wallet_id, address, amount, raw_amount,
			kind)
		SELECT gen_random_uuid(), deposit.blockchain_id, @event, 'customer', 0, @asset, deposit.wallet_id,
		       public.effect_address_spelling(identity.namespace, deposit.address), CAST(@amount AS numeric),
		       trim_scale(CAST(@amount AS numeric) * 10::numeric ^ asset.decimals)::text, 'balance_delta'
		  FROM deposit_wallets AS deposit
		  JOIN chain_runtime_identities AS identity ON identity.blockchain_id = deposit.blockchain_id
		  JOIN chain_assets AS asset ON asset.id = @asset
		 WHERE deposit.id = @deposit`, names)
	MustExec(t, db, `DELETE FROM late_work_transactions WHERE chain_transaction_id = @payment`, names)
	return names["payment"].(uuid.UUID)
}

// HoldPayment makes the payment's credit of the asset wait for the shop's answer, as its confirmation writes it.
func HoldPayment(t *testing.T, db *gorm.DB, payment, depositWallet, asset uuid.UUID) {
	t.Helper()
	MustExec(t, db, `
		INSERT INTO payment_holds (blockchain_id, chain_transaction_id, deposit_wallet_id, chain_asset_id, amount)
		SELECT effect.blockchain_id, event.chain_transaction_id, deposit.id, effect.chain_asset_id, sum(effect.amount)
		  FROM chain_events AS event
		  JOIN chain_effects AS effect ON effect.event_id = event.id
		  JOIN deposit_wallets AS deposit ON deposit.wallet_id = effect.wallet_id
		 WHERE event.chain_transaction_id = ? AND deposit.id = ? AND effect.chain_asset_id = ?
		 GROUP BY effect.blockchain_id, event.chain_transaction_id, deposit.id, effect.chain_asset_id`,
		payment, depositWallet, asset)
}
