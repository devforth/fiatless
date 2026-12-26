package canonical

import (
	"fmt"
	"os"
	"slices"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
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
	requireOwnersResolvedByIndex(t, foldedOwners, 100_000, false)
}

// The per-commit twin: with sequential scans off, the owner probes must be terms the family's address index serves.
func TestResolvingAnOwnerCanProbeTheWalletsByIndex(t *testing.T) {
	t.Run("addresses folded, as on eip155", func(t *testing.T) {
		requireOwnersResolvedByIndex(t, foldedOwners, 1_000, true)
	})
	t.Run("addresses exact, as on bitcoin", func(t *testing.T) {
		requireOwnersResolvedByIndex(t, exactOwners, 1_000, true)
	})
}

// How a family spells its addresses: its wallets of generate_series i, as an effect asks for them, and the index that
// finds them.
type ownerFamily struct {
	mode                           AddressMode
	namespace, reference           string
	decimals                       int
	treasury, walletSQL, effectSQL string
	index                          string
}

var (
	foldedOwners = ownerFamily{mode: AddressCaseInsensitive, namespace: "eip155", reference: "11155111", decimals: 18,
		treasury:  "0xAbC0000000000000000000000000000000000123",
		walletSQL: `'0x' || upper(left(md5(i::text), 8)) || md5(i::text)`, effectSQL: `lower(address)`,
		index: "idx_wallets_lower_btrim_address"}
	exactOwners = ownerFamily{mode: AddressExact, namespace: "bip122", reference: "00000008819873e925422c1ff0f99f7c",
		decimals: 8, treasury: "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx",
		walletSQL: `'tb1q' || md5(i::text) || 'owner'`, effectSQL: `address`, index: "idx_wallets_address"}
)

func requireOwnersResolvedByIndex(t *testing.T, family ownerFamily, wallets int, forceIndex bool) {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	code := "owner-" + blockchainID.String()[:8]
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Ether', 'ETH')`,
		coinID, code)
	testutil.MustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active) VALUES (?, ?, 'Ethereum', 'ETH', ?, true)`,
		chainID, code, coinID)
	testutil.MustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network) VALUES (?, ?, 'Owner plan test', 'ETH', 'testnet')`,
		blockchainID, chainID)
	if err := provisioning.Seed(t.Context(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: family.namespace, Reference: family.reference,
		NativeDecimals: family.decimals, RequiredConfirmations: 2,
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
	testutil.SeedCustodyRoot(t, db, metaID, blockchainID, family.treasury)
	testutil.MustExec(t, db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
		SELECT gen_random_uuid(), `+family.walletSQL+`, ?, i, 'm/44h/60h/0h/0/' || i
		  FROM generate_series(1, ?) AS i`, metaID, wallets)
	// Every wallet is a customer's, as on a live install; the guards would only slow the bulk load.
	testutil.WithTriggersDisabled(t, db, "deposit_wallets", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO deposit_wallets (
				id, blockchain_id, wallet_id, external_id, actual_address_type,
				address, status, requested_by
			) SELECT gen_random_uuid(), ?, id, 'customer-' || derivation_index, 'default',
			         address, 'active', 'owner-plan-test'
			    FROM wallets WHERE meta_id = ?`, blockchainID, metaID)
	})
	testutil.MustExec(t, db, `ANALYZE`)

	var customer struct {
		WalletID uuid.UUID `gorm:"column:id"`
		Address  string    `gorm:"column:address"`
	}
	if err := db.Raw(`SELECT id, `+family.effectSQL+` AS address FROM wallets WHERE meta_id = ? AND derivation_index = ?`,
		metaID, wallets/2).Scan(&customer).Error; err != nil || customer.WalletID == uuid.Nil {
		t.Fatalf("load a customer: %+v (err %v)", customer, err)
	}
	writer, err := NewWriter(db)
	if err != nil {
		t.Fatal(err)
	}
	batch := preparedBatch{BlockchainID: blockchainID, mode: family.mode}
	session, statements := testutil.CaptureSQL(db)
	one := []Effect{{Address: customer.Address, ChainAssetID: asset.ID}}
	owners, err := writer.resolveOwners(t.Context(), session, batch, one)
	owner := owners[ownerKey{address: customer.Address, asset: asset.ID}]
	if err != nil || owner == nil || owner.WalletID != customer.WalletID || len(*statements) != 1 {
		t.Fatalf("resolveOwners of one address = %+v (err %v) in %d statements, want wallet %s in one",
			owner, err, len(*statements), customer.WalletID)
	}
	first := (*statements)[0]
	if err := db.Transaction(func(tx *gorm.DB) error {
		if forceIndex {
			testutil.MustExec(t, tx, `SET LOCAL enable_seqscan = off`)
		}
		requireOwnerProbesByIndex(t, tx, first, family.index, "finding the owner")
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// A block paying every hundredth customer finds their owners in one statement, whose terms the index can serve:
	// the planner may still prefer a scan of this small table.
	var addresses []string
	if err := db.Raw(`SELECT `+family.effectSQL+` FROM wallets WHERE meta_id = ? AND derivation_index % 100 = 0`, metaID).
		Scan(&addresses).Error; err != nil {
		t.Fatal(err)
	}
	effects := make([]Effect, len(addresses))
	for index, address := range addresses {
		effects[index] = Effect{Address: address, ChainAssetID: asset.ID}
	}
	session, statements = testutil.CaptureSQL(db)
	owners, err = writer.resolveOwners(t.Context(), session, batch, effects)
	if err != nil || len(addresses) != wallets/100 || len(owners) != len(addresses) || len(*statements) != 1 {
		t.Fatalf("resolveOwners found %d owners of %d addresses (err %v) in %d statements, want all in one",
			len(owners), len(addresses), err, len(*statements))
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		testutil.MustExec(t, tx, `SET LOCAL enable_seqscan = off`)
		requireOwnerProbesByIndex(t, tx, (*statements)[0], family.index, "finding every hundredth owner")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func requireOwnerProbesByIndex(t *testing.T, db *gorm.DB, statement, index, label string) {
	t.Helper()
	nodes := testutil.PlanNodes(t, db, statement)
	for _, node := range nodes {
		if node.NodeType == "Seq Scan" && (node.RelationName == "wallets" || node.RelationName == "deposit_wallets") {
			t.Errorf("%s reads every row of %s", label, node.RelationName)
		}
	}
	if !slices.ContainsFunc(nodes, func(node testutil.PlanNode) bool {
		return node.IndexName == index
	}) {
		t.Errorf("%s never probes %s: %+v", label, index, nodes)
	}
}
