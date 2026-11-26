package testutil

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The floor POST /wallets writes for a new address, as repositories.createDepositWallet reads it: the network's live
// checkpoint less one, unlocked. A fixture that seeds an active wallet calls it before the history pass.
func SetCreationFloor(t *testing.T, db *gorm.DB, depositWalletID uuid.UUID) {
	t.Helper()
	MustExec(t, db, `
		UPDATE deposit_wallets AS wallet
		   SET history_floor_position = (SELECT GREATEST(min(checkpoint.next_position) - 1, 0)
		                                   FROM chain_sync_checkpoints AS checkpoint
		                                  WHERE checkpoint.blockchain_id = wallet.blockchain_id)
		 WHERE wallet.id = ?`, depositWalletID)
}

// A customer address as POST /wallets writes it, without the API: its address from DepositAddresses, the wallet
// active with its history pending, and each asset requested at its state's current revision.
func SeedDepositWallet(t *testing.T, db *gorm.DB, networkID uuid.UUID, externalID string, assets ...uuid.UUID) uuid.UUID {
	t.Helper()
	walletID := uuid.New()
	address, err := DepositAddresses(networkID, "seeded-"+networkID.String()[:8]+"-")(context.Background(), db, walletID)
	if err != nil {
		t.Fatalf("issue the seeded wallet's address: %v", err)
	}
	MustExec(t, db, `
		INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id, requested_address_type,
		       actual_address_type, address, status, history_sync_status, attempt_count, max_attempts,
		       next_attempt_at, completed_at, requested_by)
		VALUES (?, ?, ?, ?, 'seeded', 'seeded', ?, 'active', 'pending', 1, 1, NULL, clock_timestamp(), 'seeded-test')`,
		walletID, networkID, walletID, externalID, address)
	for _, asset := range assets {
		requested := db.Exec(`
			INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id,
			       allowlist_revision, created_at)
			SELECT ?, state.blockchain_id, state.chain_asset_id, state.allowlist_revision, clock_timestamp()
			  FROM chain_asset_states AS state WHERE state.chain_asset_id = ? AND state.blockchain_id = ?`,
			walletID, asset, networkID)
		if requested.Error != nil || requested.RowsAffected != 1 {
			t.Fatalf("request asset %s for the seeded wallet: %d row(s), %v", asset, requested.RowsAffected, requested.Error)
		}
	}
	return walletID
}

// A store's deposit address creator for a test network, as core.Manager.CreateWallet writes one on tx: the next index
// of the network's custody root, created on first use, and its wallets row. Addresses are prefix plus the index.
func DepositAddresses(networkID uuid.UUID, prefix string) func(context.Context, *gorm.DB, uuid.UUID) (string, error) {
	return func(ctx context.Context, tx *gorm.DB, walletID uuid.UUID) (string, error) {
		tx = tx.WithContext(ctx)
		if err := tx.Exec(`INSERT INTO wallet_meta (id, main_wallet, blockchain_id) VALUES (?, ?, ?)
			ON CONFLICT DO NOTHING`, uuid.NewSHA1(networkID, []byte(prefix)), prefix+"0", networkID).Error; err != nil {
			return "", err
		}
		var issued struct {
			ID        uuid.UUID `gorm:"column:id"`
			LastIndex int64     `gorm:"column:last_index"`
		}
		if err := tx.Raw(`UPDATE wallet_meta SET last_index = last_index + 1 WHERE blockchain_id = ?
			RETURNING id, last_index`, networkID).Scan(&issued).Error; err != nil {
			return "", err
		}
		address := fmt.Sprintf("%s%d", prefix, issued.LastIndex)
		return address, tx.Exec(`INSERT INTO wallets (id, address, "index", derivation_path, meta_id, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, now(), now())`, walletID, address, issued.LastIndex,
			fmt.Sprintf("m/test/%d", issued.LastIndex), issued.ID).Error
	}
}
