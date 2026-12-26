package testutil

import (
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// NewExternalID is a payout's fresh reference: the schema requires one on every payout.
func NewExternalID() *string {
	reference := "test-" + uuid.NewString()
	return &reference
}

type payoutTransfer struct {
	BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
	TxHash       string    `gorm:"column:tx_hash"`
	BlockID      uuid.UUID `gorm:"column:block_id"`
	BlockHash    string    `gorm:"column:block_hash"`
	Position     int64     `gorm:"column:position"`
	Revision     int64     `gorm:"column:revision"`
	AssetID      uuid.UUID `gorm:"column:asset_id"`
	Namespace    string    `gorm:"column:namespace"`
	Native       bool      `gorm:"column:native"`
	Mint         string    `gorm:"column:mint"`
	Treasury     string    `gorm:"column:treasury"`
	Sender       string    `gorm:"column:sender"`
	Destination  string    `gorm:"column:destination"`
	Amount       string    `gorm:"column:amount"`
	Rent         int64     `gorm:"column:rent"`
}

// LandAgain puts a transaction a reorg took back on the chain, confirmed in the block its events still name.
func LandAgain(t *testing.T, db *gorm.DB, txHash string) {
	t.Helper()
	landed := db.Exec(`
		UPDATE chain_transactions AS transaction
		   SET state = 'confirmed', reverted_at = NULL, confirmed_at = now(),
		       inclusion_block_id = event.block_id, inclusion_position = event.block_position,
		       inclusion_block_hash = event.block_hash,
		       current_confirmation_count = transaction.required_confirmation_count, remaining_confirmation_count = 0,
		       progress_percent = 100, confirmation_calculated_at = now(), scanner_stale = false, updated_at = now()
		  FROM chain_events AS event
		 WHERE transaction.tx_hash = ? AND transaction.state = 'reverted'
		   AND event.id = (SELECT id FROM chain_events WHERE chain_transaction_id = transaction.id LIMIT 1)`, txHash)
	if landed.Error != nil || landed.RowsAffected != 1 {
		t.Fatalf("put %s back on the chain: %d rows, %v", txHash, landed.RowsAffected, landed.Error)
	}
	MustExec(t, db, `UPDATE chain_events SET status = 'canonical', updated_at = now() WHERE tx_id = ?`, txHash)
}

// RecordPayoutTransfer writes the family decoder's record of the payout landed as txID: its sender's debit (a sweep's
// deposit address, else the treasury) and the destination's credit of its amount, and on Solana the rent of a token
// account its intent opened. Bitcoin's debit is the caller's spent coins.
func RecordPayoutTransfer(t *testing.T, db *gorm.DB, txID uuid.UUID) {
	t.Helper()
	recordPayoutTransfer(t, db, txID, uuid.Nil, "", true)
}

// RecordShortPayoutTransfer is a token that skims in transit: the treasury pays the whole amount and the destination is
// credited only credited, nothing at all when it is "0".
func RecordShortPayoutTransfer(t *testing.T, db *gorm.DB, txID uuid.UUID, credited string) {
	t.Helper()
	recordPayoutTransfer(t, db, txID, uuid.Nil, credited, true)
}

// RecordPayoutTransferToAnOpenAccount is a Solana token payout whose CreateIdempotent found the account already open:
// the treasury paid no rent.
func RecordPayoutTransferToAnOpenAccount(t *testing.T, db *gorm.DB, txID uuid.UUID) {
	t.Helper()
	recordPayoutTransfer(t, db, txID, uuid.Nil, "", false)
}

// RecordPaymentByHand lands a transaction no payout signed: a person pays the payout from the treasury, as the family's
// decoder records it, in the block at position. On Solana it opened the destination's account when rentLamports is set.
func RecordPaymentByHand(
	t *testing.T, db *gorm.DB, withdrawalID uuid.UUID, txHash string, position, feeAtomic, rentLamports int64,
) uuid.UUID {
	t.Helper()
	txID, blockID := uuid.New(), uuid.New()
	blockHash := "block-" + strconv.FormatInt(position, 10) + "-of-" + txHash
	MustExec(t, db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		SELECT ?, blockchain_id, ?, ?, 'its-parent', now(), 'canonical' FROM withdrawals WHERE id = ?`,
		blockID, position, blockHash, withdrawalID)
	MustExec(t, db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state, succeeded,
			sender_address, recipient_address, metadata, fee, raw_fee, effective_policy_id, effective_policy_version,
			required_confirmation_count, current_confirmation_count, remaining_confirmation_count, progress_percent,
			confirmed_at, confirmation_calculated_at, scanner_stale, created_at, updated_at
		) SELECT ?, payout.blockchain_id, ?, ?, ?, ?, 'confirmed', true, signer.main_address, payout.destination_address,
		         jsonb_build_object('destination_tag', payout.destination_tag),
		         ?::numeric / power(10::numeric, native.decimals), ?, policy.id, policy.version,
		         policy.required_confirmation_count, policy.required_confirmation_count, 0, 100, now(), now(), false, now(), now()
		    FROM withdrawals AS payout
		    JOIN chain_signer_bindings AS signer ON signer.blockchain_id = payout.blockchain_id
		    JOIN chain_assets AS native ON native.blockchain_id = payout.blockchain_id AND native.standard = 'native'
		    JOIN confirmation_policy_heads AS head ON head.blockchain_id = payout.blockchain_id
		    JOIN confirmation_policies AS policy ON policy.id = head.policy_id
		   WHERE payout.id = ?`,
		txID, txHash, blockID, position, blockHash, feeAtomic, strconv.FormatInt(feeAtomic, 10), withdrawalID)
	recordPayoutTransfer(t, db, txID, withdrawalID, "", true)
	treasuryPays := `
		WITH fee AS (
			INSERT INTO chain_events (
				id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id, event_key, tx_id, event_kind,
				source, status, finality, allowlist_revision, event_time, created_at, updated_at)
			SELECT gen_random_uuid(), landed.blockchain_id, landed.inclusion_block_id, landed.inclusion_position,
			       landed.inclusion_block_hash, landed.id, ? || landed.tx_hash, landed.tx_hash, ?, 'node', 'canonical',
			       'finalized', (SELECT max(revision) FROM asset_allowlist_revisions
			                      WHERE blockchain_id = landed.blockchain_id), now(), now(), now()
			  FROM chain_transactions AS landed WHERE landed.id = ?
			RETURNING id, blockchain_id)
		INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount,
		                           raw_amount, kind)
		SELECT gen_random_uuid(), fee.blockchain_id, fee.id, 'payer', 0, native.id,
		       public.effect_address_spelling(runtime.namespace, signer.main_address),
		       -?::numeric / power(10::numeric, native.decimals), '-' || ?, ?
		  FROM fee
		  JOIN chain_assets AS native ON native.blockchain_id = fee.blockchain_id AND native.standard = 'native'
		  JOIN chain_signer_bindings AS signer ON signer.blockchain_id = fee.blockchain_id
		  LEFT JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = fee.blockchain_id`
	MustExec(t, db, treasuryPays, "fee:", "transaction_fee", txID, feeAtomic, strconv.FormatInt(feeAtomic, 10), "fee")
	if rentLamports > 0 {
		MustExec(t, db, treasuryPays, "rent:", "solana_native_transfer", txID, rentLamports, strconv.FormatInt(rentLamports, 10),
			"balance_delta")
	}
	return txID
}

// byHand is the payout a transaction it did not sign pays; else the one that signed it.
func recordPayoutTransfer(t *testing.T, db *gorm.DB, txID, byHand uuid.UUID, credited string, rentPaid bool) {
	t.Helper()
	var payout payoutTransfer
	result := db.Raw(`
		SELECT landed.blockchain_id, landed.tx_hash, landed.inclusion_block_id AS block_id,
		       landed.inclusion_block_hash AS block_hash, landed.inclusion_position AS position,
		       (SELECT max(revision) FROM asset_allowlist_revisions WHERE blockchain_id = landed.blockchain_id) AS revision,
		       asset.id AS asset_id, COALESCE(runtime.namespace, 'eip155') AS namespace,
		       asset.standard = 'native' AS native,
		       COALESCE(asset.identity ->> 'mint', '') AS mint,
		       signer.main_address AS treasury, withdrawal.destination_address AS destination,
		       COALESCE(withdrawal.source_address, signer.main_address) AS sender,
		       trim_scale(withdrawal.amount)::text AS amount,
		       COALESCE((SELECT funded.solana_rent_lamports
		                   FROM signed_transaction_intents AS funded
		                  WHERE funded.withdrawal_id = withdrawal.id AND funded.tx_hash = landed.tx_hash), 0) AS rent
		  FROM chain_transactions AS landed
		  JOIN withdrawals AS withdrawal ON withdrawal.blockchain_id = landed.blockchain_id
		  JOIN chain_assets AS asset ON asset.id = withdrawal.chain_asset_id
		  JOIN chain_signer_bindings AS signer ON signer.blockchain_id = withdrawal.blockchain_id
		  LEFT JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = withdrawal.blockchain_id
		 WHERE landed.id = ?
		   AND (withdrawal.id = ?
		        OR EXISTS (SELECT 1 FROM signed_transaction_intents AS intent
		                 WHERE intent.withdrawal_id = withdrawal.id AND intent.tx_hash = landed.tx_hash)
		        OR EXISTS (SELECT 1 FROM bitcoin_transaction_intents AS intent
		                    WHERE intent.withdrawal_id = withdrawal.id AND intent.txid = landed.tx_hash))`,
		txID, byHand).Scan(&payout)
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("find the payout landed as %s: %d rows (%v)", txID, result.RowsAffected, result.Error)
	}
	if credited == "" {
		credited = payout.Amount
	}

	type side struct{ key, address, amount string }
	debit := side{address: payout.Sender, amount: "-" + payout.Amount}
	credit := side{address: payout.Destination, amount: credited}
	var key, kind string
	switch payout.Namespace {
	case "eip155":
		// The decoder writes EVM addresses lowercase.
		debit.address, credit.address = strings.ToLower(payout.Sender), strings.ToLower(payout.Destination)
		debit.key, credit.key = "from:"+debit.address, "to:"+credit.address
		key, kind = "evm:"+payout.TxHash+":log:0", "evm_erc20_transfer"
		if payout.Native {
			key, kind = "evm:"+payout.TxHash+":native", "evm_native_transfer"
		}
	case "tron":
		debit.key, credit.key = "from:"+payout.Sender, "to:"+payout.Destination
		key, kind = "tron:"+payout.TxHash+":log:0", "tron_trc20_transfer"
		if payout.Native {
			key, kind = "tron:"+payout.TxHash+":native:root", "tron_native_transfer"
		}
	case "solana":
		debit.key, credit.key = "acct:0", "acct:1"
		key, kind = "solana:"+payout.TxHash+":lamports", "solana_native_transfer"
		if !payout.Native {
			key, kind = "solana:"+payout.TxHash+":spl:"+payout.Mint, "solana_spl_transfer"
		}
	case "xrpl":
		debit.key, credit.key = "account:"+payout.Sender, "account:"+payout.Destination
		key, kind = "xrpl:"+payout.TxHash, "xrpl_balance_change"
	case "bip122":
		debit = side{}
		credit.key = "out:0"
		key, kind = payout.TxHash, "bitcoin_transfer"
	default:
		t.Fatalf("no payout transfer shape for namespace %q", payout.Namespace)
	}

	MustExec(t, db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision,
			event_time, created_at, updated_at
		) VALUES (gen_random_uuid(), ?, ?, ?, ?, ?, ?, ?, ?, 'node', 'canonical', 'finalized', ?, now(), now(), now())
		ON CONFLICT (blockchain_id, event_key) DO NOTHING`,
		payout.BlockchainID, payout.BlockID, payout.Position, payout.BlockHash, txID,
		key, payout.TxHash, kind, payout.Revision)
	for _, moved := range []side{debit, credit} {
		if moved.key == "" {
			continue
		}
		// The raw amount is the decoder's: atomic units.
		MustExec(t, db, `
			INSERT INTO chain_effects (
				id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
				address, amount, raw_amount, kind
			) SELECT gen_random_uuid(), event.blockchain_id, event.id, ?,
			         (SELECT COALESCE(max(effect_index) + 1, 0) FROM chain_effects WHERE event_id = event.id),
			         asset.id, ?, ?::numeric,
			         trim_scale(?::numeric * power(10::numeric, asset.decimals))::text,
			         'balance_delta'
			    FROM chain_events AS event
			    JOIN chain_assets AS asset ON asset.id = ?
			   WHERE event.blockchain_id = ? AND event.event_key = ? AND ?::numeric <> 0`,
			moved.key, moved.address, moved.amount, moved.amount, payout.AssetID,
			payout.BlockchainID, key, moved.amount)
	}
	if payout.Namespace != "solana" || payout.Rent == 0 || !rentPaid {
		return
	}
	// The decoder's lamport delta of the fee payer, fee added back: the rent of the account the payout opened.
	rentKey := "solana:" + payout.TxHash + ":lamports"
	MustExec(t, db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision,
			event_time, created_at, updated_at
		) VALUES (gen_random_uuid(), ?, ?, ?, ?, ?, ?, ?, 'solana_native_transfer', 'node', 'canonical', 'finalized', ?,
			now(), now(), now())`,
		payout.BlockchainID, payout.BlockID, payout.Position, payout.BlockHash, txID,
		rentKey, payout.TxHash, payout.Revision)
	MustExec(t, db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			address, amount, raw_amount, kind
		) SELECT gen_random_uuid(), event.blockchain_id, event.id, 'acct:0', 0, native.id, ?,
		         trim_scale(?::numeric / power(10::numeric, native.decimals)), ?, 'balance_delta'
		    FROM chain_events AS event
		    JOIN chain_assets AS native ON native.blockchain_id = event.blockchain_id AND native.asset_key = 'native'
		   WHERE event.blockchain_id = ? AND event.event_key = ?`,
		payout.Treasury, -payout.Rent, strconv.FormatInt(-payout.Rent, 10), payout.BlockchainID, rentKey)
}
