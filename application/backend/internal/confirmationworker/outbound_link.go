package confirmationworker

import (
	"fmt"
	"time"

	"fiatless/internal/models"

	"gorm.io/gorm"
)

// A scanner that reaches a sweep leg, an internal move or an EVM payout already deep confirms it before its lane links
// it: link it here.
func linkOwnOutbound(tx *gorm.DB, transaction *models.ChainTransaction, linkedBy string, now time.Time) error {
	id, network, hash := transaction.ID, transaction.BlockchainID, transaction.TxHash
	for _, link := range []struct {
		name string
		sql  string
		args []any
	}{
		{"account-model sweep leg", `
			WITH leg AS (
			    SELECT execution.id AS execution_id, intent.id AS intent_id,
			           execution.source_address, execution.destination_address
			      FROM evm_sweep_signed_transaction_intents AS intent
			      JOIN evm_sweep_leg_executions AS execution
			        ON execution.id = intent.evm_sweep_leg_execution_id
			       AND execution.blockchain_id = intent.blockchain_id
			     WHERE intent.blockchain_id = ? AND intent.tx_hash = ? AND execution.status = 'broadcast'
			), visible AS (
			    INSERT INTO project_chain_transaction_roles (chain_transaction_id, blockchain_id, role, created_at)
			    SELECT ?, ?, 'sweep', ? FROM leg
			    ON CONFLICT DO NOTHING
			)
			INSERT INTO evm_sweep_transaction_links (
			    id, evm_sweep_leg_execution_id, signed_transaction_intent_id, chain_transaction_id, blockchain_id,
			    tx_hash, source_address, destination_address, linked_by, linked_at, created_at)
			SELECT gen_random_uuid(), leg.execution_id, leg.intent_id, ?, ?, ?,
			       leg.source_address, leg.destination_address, ?, ?, ?
			  FROM leg
			ON CONFLICT DO NOTHING`,
			[]any{network, hash, id, network, now, id, network, hash, linkedBy, now, now}},
		// The lane's rows: the run's coins, then the treasury. No coins, or a coin naming the treasury, is its conflict.
		{"Bitcoin consolidation", `
			WITH run AS (
			    SELECT run.id AS run_id, intent.id AS intent_id, run.reservation_id, run.treasury_address
			      FROM bitcoin_sweep_intents AS intent
			      JOIN bitcoin_sweep_runs AS run ON run.id = intent.run_id AND run.blockchain_id = intent.blockchain_id
			     WHERE intent.blockchain_id = ? AND intent.txid = ? AND run.status IN ('signing', 'broadcast')
			), swept AS (
			    SELECT DISTINCT coin.address
			      FROM bitcoin_utxos AS coin, run
			     WHERE coin.blockchain_id = ?
			       AND (coin.reserved_by_reservation_id = run.reservation_id OR coin.spent_by_txid = ?)
			), linkable AS (
			    SELECT run.* FROM run
			     WHERE EXISTS (SELECT 1 FROM swept)
			       AND NOT EXISTS (SELECT 1 FROM swept WHERE swept.address = run.treasury_address)
			), visible AS (
			    INSERT INTO project_chain_transaction_roles (chain_transaction_id, blockchain_id, role, created_at)
			    SELECT ?, ?, 'sweep', ? FROM linkable
			    ON CONFLICT DO NOTHING
			)
			INSERT INTO bitcoin_sweep_transaction_links (
			    id, run_id, sweep_intent_id, chain_transaction_id, blockchain_id, tx_hash, address, is_treasury,
			    linked_by, linked_at)
			SELECT gen_random_uuid(), linkable.run_id, linkable.intent_id, ?, ?, ?, owned.address, owned.is_treasury,
			       ?, clock_timestamp()
			  FROM linkable
			 CROSS JOIN LATERAL (
			     SELECT swept.address, FALSE AS is_treasury FROM swept
			     UNION ALL
			     SELECT linkable.treasury_address, TRUE) AS owned
			ON CONFLICT DO NOTHING`,
			[]any{network, hash, network, hash, id, network, now, id, network, hash, linkedBy}},
		// As the EVM payout lane links one: the confirmation guard needs the visibility row at COMMIT.
		{"EVM payout", `
			WITH linked AS (
			    UPDATE withdrawals AS withdrawal
			       SET status = 'confirming', chain_transaction_id = ?, updated_at = ?
			      FROM signed_transaction_intents AS intent
			     WHERE intent.blockchain_id = ? AND intent.tx_hash = ? AND intent.protocol = 'evm'
			       AND withdrawal.id = intent.withdrawal_id AND withdrawal.blockchain_id = intent.blockchain_id
			       AND withdrawal.kind = 'payout'
			       AND withdrawal.status = 'broadcast' AND withdrawal.tx_hash = intent.tx_hash
			    RETURNING withdrawal.id
			)
			INSERT INTO project_chain_transaction_roles (chain_transaction_id, blockchain_id, role, created_at)
			SELECT ?, ?, 'withdrawal', ? FROM linked
			ON CONFLICT DO NOTHING`,
			[]any{id, now, network, hash, id, network, now}},
		// A sweep or gas top-up, on every protocol and in any status (a crash can leave a landed one signing): its legs
		// post from effects (InternalMoveLeg), which need this visibility row, and a broadcast one confirms.
		{"internal move", `
			WITH moved AS (
			    SELECT withdrawal.id, intent.tx_hash
			      FROM signed_transaction_intents AS intent
			      JOIN withdrawals AS withdrawal
			        ON withdrawal.id = intent.withdrawal_id AND withdrawal.blockchain_id = intent.blockchain_id
			     WHERE intent.blockchain_id = ? AND intent.tx_hash = ? AND withdrawal.kind <> 'payout'
			), linked AS (
			    UPDATE withdrawals AS withdrawal
			       SET status = 'confirming', chain_transaction_id = ?, updated_at = ?
			      FROM moved
			     WHERE withdrawal.id = moved.id AND withdrawal.status = 'broadcast' AND withdrawal.tx_hash = moved.tx_hash
			)
			INSERT INTO project_chain_transaction_roles (chain_transaction_id, blockchain_id, role, created_at)
			SELECT ?, ?, 'sweep', ? FROM moved
			ON CONFLICT DO NOTHING`,
			[]any{network, hash, id, now, id, network, now}},
	} {
		if err := tx.Exec(link.sql, link.args...).Error; err != nil {
			return fmt.Errorf("link the confirmed transaction's %s: %w", link.name, err)
		}
	}
	return nil
}
