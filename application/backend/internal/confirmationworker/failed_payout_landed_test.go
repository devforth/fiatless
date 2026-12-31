package confirmationworker

import (
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// What a node that answered wrongly leaves: the schema refuses to fail a move whose bytes may land.
func failWhileItMayLand(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID, fence int64) {
	t.Helper()
	testutil.PastThePayoutEndingRules(t, db, func(tx *gorm.DB) {
		if err := outbound.FailExhausted(tx, withdrawalID, fence, "lane"); err != nil {
			t.Fatalf("fail the withdrawal: %v", err)
		}
	})
}

// Before: only an EVM payout's landing was named, so on Tron, XRPL, Solana and Bitcoin a payout failed on a proof that
// turned out wrong was paid by the treasury while the ledger had given its holds back, and nothing said so.
func TestAFailedPayoutWhoseOwnBytesLandIsNamedOnEveryFamily(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		network  treasuryNetwork
		protocol string
	}{
		{tronTreasury, "tron"}, {xrplTreasury, "xrpl"}, {solanaTreasury, "solana"}, {taprootTreasury, "bitcoin"},
	} {
		t.Run(test.protocol, func(t *testing.T) {
			hash := spelled(test.protocol, strings.Repeat("6d", 32))
			f := seedTreasuryNetwork(t, test.network)
			withdrawalID := uuid.New()
			mustExec(t, f.db, `
				INSERT INTO withdrawals (
					id, blockchain_id, chain_asset_id, amount,
					destination_type, destination_address, fee_policy, status, max_attempts, next_attempt_at,
					requested_by, created_at, updated_at, external_id
				) VALUES (?, ?, ?, 2.5, 'address', ?, 'normal', 'queued', 10, now(),
					'failed-landing-test', now(), now(), gen_random_uuid()::text)`, withdrawalID, f.blockchainID, f.assetID, f.network.foreign)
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
			columns, values := intentTerms(test.protocol)
			mustExec(t, f.db, `
				INSERT INTO signed_transaction_intents (
					id, withdrawal_id, blockchain_id, chain_asset_id, signing_generation, withdrawal_fencing_token,
					protocol, protocol_identity, tx_hash, signed_transaction_bytes, signed_transaction_sha256,
					signer_key_reference, signed_by, signed_at`+columns+`
				) VALUES (?, ?, ?, ?, 1, ?, ?, '{}'::jsonb, ?, '\x01'::bytea, sha256('\x01'::bytea),
					'fixture', 'lane', clock_timestamp()`+values+`)`,
				uuid.New(), withdrawalID, f.blockchainID, f.assetID, fence, test.protocol, hash)
			failWhileItMayLand(t, f.db, withdrawalID, fence)

			f.record(t, treasuryTransaction{position: 50, pending: true, effects: []treasuryEffect{
				{address: f.network.foreign, amount: "1"},
			}})
			landed, _ := f.record(t, treasuryTransaction{position: 60, hash: hash, pending: true,
				effects: []treasuryEffect{
					{address: f.network.treasury, amount: "-2.5"}, {address: f.network.foreign, amount: "2.5"},
				}})
			if test.protocol == "bitcoin" {
				// An outcome nobody recorded is named too: only one known to have failed is not.
				testutil.WithTriggersDisabled(t, f.db, "chain_transactions", func(tx *gorm.DB) {
					mustExec(t, tx, `UPDATE chain_transactions SET succeeded = NULL WHERE id = ?`, landed)
				})
			}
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
