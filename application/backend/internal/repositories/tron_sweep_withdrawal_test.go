package repositories_test

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/testutil"
)

// Tron takes an expiration at most a day past the transaction's own time, which is its signing time.
func TestATronIntentExpiresAtMostADayAfterItWasSigned(t *testing.T) {
	t.Parallel()
	f := seedTronOutboundFixture(t)
	execution := f.claim(t)
	intentID := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO signed_transaction_intents (
			id, withdrawal_id, blockchain_id, chain_asset_id, signing_generation, withdrawal_fencing_token, protocol,
			protocol_identity, tx_hash, signed_transaction_bytes, signed_transaction_sha256, signer_key_reference,
			signer_key_version, signed_by, signed_at
		) VALUES (?, ?, ?, ?, ?, ?, 'tron', '{}'::jsonb, ?, ?, ?, ?, 'local-signer-v1', ?, now())`,
		intentID, f.withdrawalID, f.blockchainID, f.assetID, execution.Lease.AttemptCount,
		execution.Lease.FencingToken, strings.Repeat("c", 64), []byte("day-test"), make([]byte, 32),
		"local-chain-signer-binding-v1:"+f.blockchainID.String(), execution.Lease.Owner)
	sidecar := func(past string) error {
		return f.db.Exec(`
			INSERT INTO tron_transaction_intents (signed_transaction_intent_id, withdrawal_id, blockchain_id, expiration)
			SELECT id, withdrawal_id, blockchain_id, signed_at + interval '24 hours' + ?::interval
			  FROM signed_transaction_intents WHERE id = ?`, past, intentID).Error
	}
	testutil.RequireRefusal(t, sidecar("1 microsecond"), "23514", "tron_intent_expires_within_a_day",
		"an expiration a day and a microsecond past signing")
	if err := sidecar("0"); err != nil {
		t.Fatalf("control: an expiration exactly a day past signing: %v", err)
	}
}

// A sweep's transfer leaves its deposit address for the treasury: that, and not a treasury debit, pays it.
func TestASweepIsPaidByTheTransferFromItsDepositAddress(t *testing.T) {
	t.Parallel()
	f := seedTronOutboundFixture(t)
	deposit := tronTestAddress(t, 0x44)
	wallet := seedTronDepositWallet(t, f.db, f.blockchainID, deposit)
	testutil.MustExec(t, f.db, `UPDATE chain_asset_states SET sweep_enabled = true, updated_at = clock_timestamp()
		WHERE chain_asset_id = ?`, f.assetID)
	sweep := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, allowlist_revision, kind, source_wallet_id, source_address,
			max_fee_atomic, amount, raw_amount, destination_type, destination_address, fee_policy, status,
			next_attempt_at, requested_by)
		VALUES (?, ?, ?, 1, 'sweep', ?, ?, 1100000, 2.5, '2.5', 'address', ?, 'normal', 'queued', now(), 'sweep-test')`,
		sweep, f.blockchainID, f.assetID, wallet, deposit, f.signer.Address())
	txHash := strings.Repeat("ab", 32)
	testutil.WithTriggersDisabled(t, f.db, "signed_transaction_intents", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO signed_transaction_intents (
				id, withdrawal_id, blockchain_id, chain_asset_id, signing_generation, withdrawal_fencing_token, protocol,
				protocol_identity, tx_hash, signed_transaction_bytes, signed_transaction_sha256, signer_key_reference,
				signer_key_version, signed_by, signed_at
			) VALUES (gen_random_uuid(), ?, ?, ?, 1, 1, 'tron', '{}'::jsonb, ?, '\x01', ?, 'key', 'v1', 'sweep-test',
			        now())`, sweep, f.blockchainID, f.assetID, txHash, make([]byte, 32))
	})
	transaction := f.observeTronInclusion(t, txHash, 270_000)
	var movement string
	if err := f.db.Raw(`SELECT withdrawal_transfer_movement(?, ?)`, sweep, transaction).Scan(&movement).Error; err != nil {
		t.Fatal(err)
	}
	if movement != "paid" {
		t.Fatalf("the sweep's transfer from %s to the treasury reads %q, want paid", deposit, movement)
	}
}

// An active customer address on the network, spelled as the family spells it.
func seedTronDepositWallet(t *testing.T, db *gorm.DB, networkID uuid.UUID, address string) uuid.UUID {
	t.Helper()
	wallet := uuid.New()
	testutil.MustExec(t, db, `INSERT INTO wallet_meta (id, main_wallet, blockchain_id) VALUES (?, ?, ?)
		ON CONFLICT DO NOTHING`, uuid.New(), address, networkID)
	testutil.MustExec(t, db, `
		INSERT INTO wallets (id, address, "index", derivation_path, meta_id, created_at, updated_at)
		SELECT ?, ?, 1, 'm/test/1', meta.id, now(), now() FROM wallet_meta AS meta WHERE meta.blockchain_id = ?`,
		wallet, address, networkID)
	testutil.MustExec(t, db, `
		INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id, requested_address_type,
		       actual_address_type, address, status, history_sync_status, attempt_count, max_attempts,
		       next_attempt_at, completed_at, requested_by)
		VALUES (?, ?, ?, 'sweep-customer', 'default', 'default', ?, 'active', 'pending', 1, 1, NULL,
		        clock_timestamp(), 'sweep-test')`, wallet, networkID, wallet, address)
	return wallet
}
