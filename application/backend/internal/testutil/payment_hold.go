package testutil

import (
	"testing"
	"time"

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

// SendHeldPayment holds the payment's credit of the asset and answers it with an address, as the shop's accepted answer
// is stored. Returns the hold.
func SendHeldPayment(t *testing.T, db *gorm.DB, payment, depositWallet, asset uuid.UUID, address string) uuid.UUID {
	t.Helper()
	HoldPayment(t, db, payment, depositWallet, asset)
	var hold uuid.UUID
	if err := db.Raw(`UPDATE payment_holds SET status = 'sending', destination_address = ?, answered_at = clock_timestamp()
		WHERE chain_transaction_id = ? AND deposit_wallet_id = ? AND chain_asset_id = ? RETURNING id`,
		address, payment, depositWallet, asset).Row().Scan(&hold); err != nil {
		t.Fatalf("answer the held payment: %v", err)
	}
	return hold
}

// QueueSend is the queued row that sends amount of the hold's money where its answer says, as the planner writes it.
func QueueSend(t *testing.T, db *gorm.DB, hold uuid.UUID, amount, maxFee string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	MustExec(t, db, `
		INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, kind, source_wallet_id, source_address, max_fee_atomic,
		       amount, destination_type, destination_address, destination_tag, payment_hold_id, fee_policy, status,
		       next_attempt_at, max_attempts, requested_by, created_at, updated_at)
		SELECT ?, hold.blockchain_id, hold.chain_asset_id, 'sweep', deposit.id, deposit.address, ?::numeric, ?::numeric,
		       'address', hold.destination_address, hold.destination_tag, hold.id, 'normal', 'queued', clock_timestamp(), 20,
		       'returns-test', clock_timestamp(), clock_timestamp()
		  FROM payment_holds AS hold JOIN deposit_wallets AS deposit ON deposit.id = hold.deposit_wallet_id
		 WHERE hold.id = ?`, id, maxFee, amount, hold)
	return id
}

// AnsweredAt is the time of the hold's last answer.
func AnsweredAt(t *testing.T, db *gorm.DB, hold uuid.UUID) time.Time {
	t.Helper()
	var at time.Time
	if err := db.Raw(`SELECT answered_at FROM payment_holds WHERE id = ?`, hold).Row().Scan(&at); err != nil {
		t.Fatalf("read when the held payment was answered: %v", err)
	}
	return at
}

// AnswerAnewDuring runs slow, which read the hold's answer and waits to end it, while the shop is asked and names
// address.
func AnswerAnewDuring(t *testing.T, db *gorm.DB, hold uuid.UUID, address string, slow func() error) {
	t.Helper()
	answer := db.Begin()
	defer answer.Rollback()
	MustExec(t, answer, `UPDATE payment_holds SET status = 'waiting', destination_address = NULL WHERE id = ?`, hold)
	MustExec(t, answer, `UPDATE payment_holds SET status = 'sending', destination_address = ?,
		answered_at = clock_timestamp() WHERE id = ?`, address, hold)
	ended := make(chan error, 1)
	go func() { ended <- slow() }()
	waitForAWaiter(t, db)
	if err := answer.Commit().Error; err != nil {
		t.Fatalf("commit the newer answer: %v", err)
	}
	if err := <-ended; err != nil {
		t.Fatalf("the slow one: %v", err)
	}
}
