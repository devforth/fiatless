package canonical

import (
	"fmt"
	"os"
	"slices"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/testutil"
)

func TestMain(m *testing.M) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		fmt.Fprintln(os.Stderr, "start shared postgres:", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

// At 100k eip155 customer addresses, stored EIP-55, finding an effect's owner probes the wallets by index.
func TestResolvingAnEIP155OwnerProbesTheWalletsByIndex(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	code := "owner-" + blockchainID.String()[:8]
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol, is_active) VALUES (?, ?, 'Ether', 'ETH', true)`,
		coinID, code)
	testutil.MustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active) VALUES (?, ?, 'Ethereum', 'ETH', ?, true)`,
		chainID, code, coinID)
	testutil.MustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network) VALUES (?, ?, 'Owner plan test', 'ETH', 'testnet')`,
		blockchainID, chainID)
	if err := provisioning.Seed(t.Context(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "eip155", Reference: "11155111",
		NativeDecimals: 18, RequiredConfirmations: 2,
		ProvisioningReason: "owner plan test", VerificationSource: "test",
	}}, "owner-plan-test"); err != nil {
		t.Fatalf("provision the network: %v", err)
	}
	var asset struct {
		ID       uuid.UUID `gorm:"column:id"`
		Revision int64     `gorm:"column:registered_revision"`
	}
	if err := db.Raw(`SELECT id, registered_revision FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'`,
		blockchainID).Scan(&asset).Error; err != nil || asset.ID == uuid.Nil {
		t.Fatalf("load the native asset: %+v (err %v)", asset, err)
	}
	metaID := uuid.New()
	testutil.MustExec(t, db, `INSERT INTO wallet_meta (id, main_wallet, last_index, blockchain_id) VALUES (?, ?, 0, ?)`,
		metaID, "0xAbC0000000000000000000000000000000000123", blockchainID)
	testutil.MustExec(t, db, `
		INSERT INTO wallets (id, address, meta_id, index, derivation_path)
		SELECT gen_random_uuid(), '0x' || upper(left(md5(i::text), 8)) || md5(i::text), ?, i, 'm/44h/60h/0h/0/' || i
		  FROM generate_series(1, 100000) AS i`, metaID)
	// Every wallet is a customer's, as on a live install; the guards would only slow the bulk load.
	testutil.WithTriggersDisabled(t, db, "deposit_wallets", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO deposit_wallets (
				id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type,
				address, status, next_attempt_at, completed_at, requested_by
			) SELECT gen_random_uuid(), ?, id, 'customer-' || index, 'default', 'default',
			         address, 'active', NULL, now(), 'owner-plan-test'
			    FROM wallets WHERE meta_id = ?`, blockchainID, metaID)
	})
	testutil.WithTriggersDisabled(t, db, "deposit_wallet_requested_assets", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision)
			SELECT id, blockchain_id, ?, ? FROM deposit_wallets WHERE blockchain_id = ?`,
			asset.ID, asset.Revision, blockchainID)
	})
	testutil.MustExec(t, db, `ANALYZE`)

	var customer struct {
		WalletID uuid.UUID `gorm:"column:id"`
		Address  string    `gorm:"column:address"`
	}
	if err := db.Raw(`SELECT id, lower(address) AS address FROM wallets WHERE meta_id = ? AND index = 50000`,
		metaID).Scan(&customer).Error; err != nil || customer.WalletID == uuid.Nil {
		t.Fatalf("load a customer: %+v (err %v)", customer, err)
	}
	writer, err := NewWriter(db)
	if err != nil {
		t.Fatal(err)
	}
	session, statements := testutil.CaptureSQL(db)
	owner, err := writer.resolveWallet(t.Context(), session,
		preparedBatch{Batch: Batch{BlockchainID: blockchainID}, mode: AddressCaseInsensitive},
		Effect{Address: customer.Address, ChainAssetID: asset.ID})
	if err != nil || owner == nil || owner.WalletID != customer.WalletID || len(*statements) != 1 {
		t.Fatalf("resolveWallet = %+v (err %v) in %d statements, want wallet %s in one",
			owner, err, len(*statements), customer.WalletID)
	}

	nodes := testutil.PlanNodes(t, db, (*statements)[0])
	for _, node := range nodes {
		if node.NodeType == "Seq Scan" && (node.RelationName == "wallets" || node.RelationName == "deposit_wallets") {
			t.Errorf("finding the owner reads every row of %s", node.RelationName)
		}
	}
	if !slices.ContainsFunc(nodes, func(node testutil.PlanNode) bool {
		return node.IndexName == "idx_wallets_lower_btrim_address"
	}) {
		t.Errorf("finding the owner never probes idx_wallets_lower_btrim_address: %+v", nodes)
	}
}
