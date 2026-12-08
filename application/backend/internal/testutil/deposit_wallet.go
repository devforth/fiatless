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
// active with its history pending, and each asset requested.
func SeedDepositWallet(t *testing.T, db *gorm.DB, networkID uuid.UUID, externalID string, assets ...uuid.UUID) uuid.UUID {
	t.Helper()
	walletID := uuid.New()
	address, err := DepositAddresses(networkID, "seeded-"+networkID.String()[:8]+"-")(context.Background(), db, walletID)
	if err != nil {
		t.Fatalf("issue the seeded wallet's address: %v", err)
	}
	MustExec(t, db, `
		INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id, actual_address_type, address, status,
		       history_sync_status, requested_by)
		VALUES (?, ?, ?, ?, 'seeded', ?, 'active', 'pending', 'seeded-test')`,
		walletID, networkID, walletID, externalID, address)
	for _, asset := range assets {
		requested := db.Exec(`
			INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id, created_at)
			SELECT ?, asset.blockchain_id, asset.id, clock_timestamp()
			  FROM chain_assets AS asset WHERE asset.id = ? AND asset.blockchain_id = ?`,
			walletID, asset, networkID)
		if requested.Error != nil || requested.RowsAffected != 1 {
			t.Fatalf("request asset %s for the seeded wallet: %d row(s), %v", asset, requested.RowsAffected, requested.Error)
		}
	}
	return walletID
}

// The binding that names a network's treasury, as its first start writes it; one already there stays.
func BindTreasury(t *testing.T, db *gorm.DB, networkID uuid.UUID, treasury string) {
	t.Helper()
	MustExec(t, db, `
		INSERT INTO chain_signer_bindings (blockchain_id, signer_profile, derivation_scheme, coin_type, main_address,
		       main_derivation_path, activated_at, created_by, change_reason, created_at)
		VALUES (?, 'seeded', 'bip44', 0, ?, 'm/0', now(), 'seeded-test', 'the treasury a first start binds', now())
		ON CONFLICT DO NOTHING`, networkID, treasury)
}

// A network's custody root, its treasury bound.
func SeedCustodyRoot(t *testing.T, db *gorm.DB, rootID, networkID uuid.UUID, treasury string) {
	t.Helper()
	BindTreasury(t, db, networkID, treasury)
	MustExec(t, db, `INSERT INTO wallet_meta (id, blockchain_id) VALUES (?, ?) ON CONFLICT DO NOTHING`, rootID, networkID)
}

// A store's deposit address creator for a test network, as core.Manager.CreateWallet writes one on tx: the next index
// of the network's custody root, created on first use, and its wallets row. Addresses are prefix plus the index.
func DepositAddresses(networkID uuid.UUID, prefix string) func(context.Context, *gorm.DB, uuid.UUID) (string, error) {
	return func(ctx context.Context, tx *gorm.DB, walletID uuid.UUID) (string, error) {
		tx = tx.WithContext(ctx)
		if err := tx.Exec(`INSERT INTO wallet_meta (id, blockchain_id) VALUES (?, ?)
			ON CONFLICT DO NOTHING`, uuid.NewSHA1(networkID, []byte(prefix)), networkID).Error; err != nil {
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
		return address, tx.Exec(`INSERT INTO wallets (id, address, derivation_index, derivation_path, meta_id, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, now(), now())`, walletID, address, issued.LastIndex,
			fmt.Sprintf("m/test/%d", issued.LastIndex), issued.ID).Error
	}
}
