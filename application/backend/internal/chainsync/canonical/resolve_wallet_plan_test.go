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

// At 100k eip155 customer addresses, stored EIP-55, the planner itself probes the wallets by index for an owner.
func TestResolvingAnEIP155OwnerProbesTheWalletsByIndex(t *testing.T) {
	testutil.Budget(t)
	requireOwnersResolvedByIndex(t, 100_000, false)
}

// The per-commit twin: with sequential scans off, the owner probes must be terms idx_wallets_lower_btrim_address serves.
func TestResolvingAnEIP155OwnerCanProbeTheWalletsByIndex(t *testing.T) {
	requireOwnersResolvedByIndex(t, 1_000, true)
}

func requireOwnersResolvedByIndex(t *testing.T, wallets int, forceIndex bool) {
	t.Helper()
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
		  FROM generate_series(1, ?) AS i`, metaID, wallets)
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
	if err := db.Raw(`SELECT id, lower(address) AS address FROM wallets WHERE meta_id = ? AND index = ?`,
		metaID, wallets/2).Scan(&customer).Error; err != nil || customer.WalletID == uuid.Nil {
		t.Fatalf("load a customer: %+v (err %v)", customer, err)
	}
	writer, err := NewWriter(db)
	if err != nil {
		t.Fatal(err)
	}
	batch := preparedBatch{Batch: Batch{BlockchainID: blockchainID}, mode: AddressCaseInsensitive}
	session, statements := testutil.CaptureSQL(db)
	owner, err := writer.resolveWallet(t.Context(), session, batch, Effect{Address: customer.Address, ChainAssetID: asset.ID})
	if err != nil || owner == nil || owner.WalletID != customer.WalletID || len(*statements) != 1 {
		t.Fatalf("resolveWallet = %+v (err %v) in %d statements, want wallet %s in one",
			owner, err, len(*statements), customer.WalletID)
	}
	first := (*statements)[0]
	if err := db.Transaction(func(tx *gorm.DB) error {
		if forceIndex {
			testutil.MustExec(t, tx, `SET LOCAL enable_seqscan = off`)
		}
		requireOwnerProbesByIndex(t, tx, first, "finding the owner")
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// A block paying every hundredth customer finds their owners in one statement, whose terms the index can serve:
	// the planner may still prefer a scan of this small table.
	var addresses []string
	if err := db.Raw(`SELECT lower(address) FROM wallets WHERE meta_id = ? AND index % 100 = 0`, metaID).
		Scan(&addresses).Error; err != nil {
		t.Fatal(err)
	}
	effects := make([]Effect, len(addresses))
	for index, address := range addresses {
		effects[index] = Effect{Address: address, ChainAssetID: asset.ID}
	}
	session, statements = testutil.CaptureSQL(db)
	owners, err := writer.resolveOwners(t.Context(), session, batch, effects)
	if err != nil || len(addresses) != wallets/100 || len(owners) != len(addresses) || len(*statements) != 1 {
		t.Fatalf("resolveOwners found %d owners of %d addresses (err %v) in %d statements, want all in one",
			len(owners), len(addresses), err, len(*statements))
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		testutil.MustExec(t, tx, `SET LOCAL enable_seqscan = off`)
		requireOwnerProbesByIndex(t, tx, (*statements)[0], "finding every hundredth owner")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func requireOwnerProbesByIndex(t *testing.T, db *gorm.DB, statement, label string) {
	t.Helper()
	nodes := testutil.PlanNodes(t, db, statement)
	for _, node := range nodes {
		if node.NodeType == "Seq Scan" && (node.RelationName == "wallets" || node.RelationName == "deposit_wallets") {
			t.Errorf("%s reads every row of %s", label, node.RelationName)
		}
	}
	if !slices.ContainsFunc(nodes, func(node testutil.PlanNode) bool {
		return node.IndexName == "idx_wallets_lower_btrim_address"
	}) {
		t.Errorf("%s never probes idx_wallets_lower_btrim_address: %+v", label, nodes)
	}
}
