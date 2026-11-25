package confirmationworker

import (
	"strings"
	"testing"

	"fiatless/internal/outbound"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// Before: only an EVM payout's landing was named, so on Tron, XRPL, Solana and Bitcoin a payout failed on a proof that
// turned out wrong was paid by the treasury while the ledger had given its holds back, and nothing said so.
func TestAFailedPayoutWhoseOwnBytesLandIsNamedOnEveryFamily(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		network          treasuryNetwork
		protocol, scheme string
		coinType         int
		hash             string
	}{
		{tronTreasury, "tron", "bip44", 195, strings.Repeat("6d", 32)},
		{xrplTreasury, "xrpl", "xrpl", 144, "0x" + strings.Repeat("6d", 32)},
		{solanaTreasury, "solana", "ed25519", 501, "0x" + strings.Repeat("6d", 64)},
		{taprootTreasury, "bitcoin", "bip86", 1, "0x" + strings.Repeat("6d", 32)},
	} {
		t.Run(test.protocol, func(t *testing.T) {
			f := seedTreasuryNetwork(t, test.network)
			mustExec(t, f.db, `
				INSERT INTO chain_signer_bindings (
					blockchain_id, signer_profile, derivation_scheme, coin_type, main_address,
					main_derivation_path, activated_at, created_by, change_reason
				) VALUES (?, 'local', ?, ?, ?, 'm/0', now(), 'test', 'fixture')`,
				f.blockchainID, test.scheme, test.coinType, f.network.treasury)
			withdrawalID := uuid.New()
			mustExec(t, f.db, `
				INSERT INTO withdrawals (
					id, blockchain_id, chain_asset_id, allowlist_revision, source, amount, raw_amount,
					destination_type, destination_address, fee_policy, status, max_attempts, next_attempt_at,
					requested_by, created_at, updated_at
				) VALUES (?, ?, ?, 1, 'treasury', 2.5, '2.5', 'address', ?, 'normal', 'queued', 10, now(),
					'failed-landing-test', now(), now())`, withdrawalID, f.blockchainID, f.assetID, f.network.foreign)
			// Its lane claims and signs it, recording the hash before any send, then fails it on its proof.
			var fence int64
			if err := f.db.Raw(`
				UPDATE withdrawals
				   SET status = 'signing', next_attempt_at = NULL, lease_owner = 'lane',
				       lease_acquired_at = clock_timestamp(), lease_expires_at = clock_timestamp() + interval '1 minute',
				       lease_fencing_token = lease_fencing_token + 1, attempt_count = attempt_count + 1,
				       last_attempt_at = clock_timestamp(), updated_at = clock_timestamp()
				 WHERE id = ?
				RETURNING lease_fencing_token`, withdrawalID).Row().Scan(&fence); err != nil {
				t.Fatalf("claim the payout: %v", err)
			}
			mustExec(t, f.db, `
				INSERT INTO signed_transaction_intents (
					id, withdrawal_id, blockchain_id, chain_asset_id, signing_generation, withdrawal_fencing_token,
					protocol, protocol_identity, tx_hash, signed_transaction_bytes, signed_transaction_sha256,
					serializer, signer_key_reference, signer_key_version, signed_by, signed_at
				) VALUES (?, ?, ?, ?, 1, ?, ?, '{}'::jsonb, ?, '\x01'::bytea, sha256('\x01'::bytea), 'fixture',
					'fixture', 'fixture', 'lane', clock_timestamp())`,
				uuid.New(), withdrawalID, f.blockchainID, f.assetID, fence, test.protocol, test.hash)
			if err := f.db.Transaction(func(tx *gorm.DB) error {
				return outbound.FailExhausted(tx, withdrawalID, fence, "lane")
			}); err != nil {
				t.Fatalf("fail the payout: %v", err)
			}

			landed, _ := f.record(t, treasuryTransaction{position: 60, hash: test.hash, pending: true,
				effects: []treasuryEffect{
					{address: f.network.treasury, amount: "-2.5"}, {address: f.network.foreign, amount: "2.5"},
				}})
			f.drain(t)
			want := treasuryIncident{TransactionID: landed, WalletID: f.walletID, AssetID: f.assetID,
				Amount: decimal.RequireFromString("-2.5"), Kind: "failed_payout_landed"}
			if got := f.incidents(t); len(got) != 1 || got[0].TransactionID != want.TransactionID ||
				got[0].WalletID != want.WalletID || got[0].AssetID != want.AssetID ||
				!got[0].Amount.Equal(want.Amount) || got[0].Kind != want.Kind {
				t.Fatalf("incidents = %+v, want only %+v", got, want)
			}
		})
	}
}
