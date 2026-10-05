package testutil

import (
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// RecordTronTransfer writes what the Tron decoder records for the payout signed as txHash, under the decoder's key: the
// treasury's debit and the destination's credit of its amount, in one canonical event of transaction txID.
func RecordTronTransfer(
	t *testing.T, db *gorm.DB, txHash string, txID, blockID uuid.UUID, blockHash string, position int64,
) {
	t.Helper()
	eventID := uuid.New()
	MustExec(t, db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision,
			event_time, created_at, updated_at
		) SELECT ?, withdrawal.blockchain_id, ?, ?, ?, ?,
		         'tron:' || ?::text || CASE asset.standard WHEN 'native' THEN ':native:root' ELSE ':log:0' END, ?,
		         CASE asset.standard WHEN 'native' THEN 'tron_native_transfer' ELSE 'tron_trc20_transfer' END,
		         'node', 'canonical', 'finalized', 1, now(), now(), now()
		    FROM signed_transaction_intents AS intent
		    JOIN withdrawals AS withdrawal ON withdrawal.id = intent.withdrawal_id
		    JOIN chain_assets AS asset ON asset.id = withdrawal.chain_asset_id
		   WHERE intent.tx_hash = ?`,
		eventID, blockID, position, blockHash, txID, txHash, txHash, txHash)
	MustExec(t, db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			address, amount, raw_amount, kind
		) SELECT gen_random_uuid(), withdrawal.blockchain_id, ?, side.key, side.position, withdrawal.chain_asset_id,
		         side.address, side.sign * withdrawal.amount,
		         CASE WHEN side.sign < 0 THEN '-' ELSE '' END ||
		             trim_scale(withdrawal.amount * power(10::numeric, asset.decimals))::text,
		         'balance_delta'
		    FROM signed_transaction_intents AS intent
		    JOIN withdrawals AS withdrawal ON withdrawal.id = intent.withdrawal_id
		    JOIN chain_assets AS asset ON asset.id = withdrawal.chain_asset_id
		    JOIN chain_signer_bindings AS signer ON signer.blockchain_id = withdrawal.blockchain_id
		   CROSS JOIN LATERAL (VALUES ('from:' || signer.main_address, 0, signer.main_address, -1),
		                              ('to:' || withdrawal.destination_address, 1, withdrawal.destination_address, 1))
		         AS side(key, position, address, sign)
		   WHERE intent.tx_hash = ?`, eventID, txHash)
	var effects int64
	if err := db.Raw(`SELECT count(*) FROM chain_effects WHERE event_id = ?`, eventID).Scan(&effects).Error; err != nil ||
		effects != 2 {
		t.Fatalf("recorded %d transfer effects for %s (%v), want the debit and the credit", effects, txHash, err)
	}
}
