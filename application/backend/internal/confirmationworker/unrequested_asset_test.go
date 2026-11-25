package confirmationworker

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Home's arriving query as the console ships it, so a rewrite of it is held to the same rule.
func consoleArrivingSQL(t *testing.T) string {
	t.Helper()
	source, err := os.ReadFile(filepath.Join("..", "..", "..", "frontend", "admin-app", "api", "overview.ts"))
	if err != nil {
		t.Fatalf("read the console's overview.ts: %v", err)
	}
	match := regexp.MustCompile("(?s)export const ARRIVING_SQL = `(.*?)`;").FindSubmatch(source)
	if match == nil {
		t.Fatal("overview.ts no longer declares ARRIVING_SQL as one template literal")
	}
	return string(match[1])
}

// Home's arriving sums for the network, read as the console: "asset amount".
func homeArriving(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) []string {
	t.Helper()
	var arriving []string
	testutil.WithPostgresRole(t, db, testutil.PostgresAdminRole, func(console *gorm.DB) {
		if err := console.Raw(`SELECT chain_asset_id || ' ' || trim_scale(amount::numeric) FROM (`+
			consoleArrivingSQL(t)+`) AS home WHERE blockchain_id = ? ORDER BY 1`, blockchainID).
			Scan(&arriving).Error; err != nil {
			t.Fatalf("Home's arriving query as fiatless_admin: %v", err)
		}
	})
	return arriving
}

// Customer C asked for ether only; resolveWallet credits nothing else, so neither may the console.
func seedEtherOnlyCustomer(t *testing.T, f evmCustomers) (string, uuid.UUID) {
	t.Helper()
	address := common.HexToAddress("0x" + strings.Repeat("c3", 20)).Hex()
	walletID, depositID := uuid.New(), uuid.MustParse("00000000-0000-4000-8000-00000000000c")
	mustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		SELECT ?, ?, id, 3, 'm/44''/60''/0''/0/3', now(), now() FROM wallet_meta WHERE blockchain_id = ?`,
		walletID, address, f.blockchainID)
	mustExec(t, f.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type,
			address, status, next_attempt_at, completed_at, requested_by
		) VALUES (?, ?, ?, 'customer-c3', 'evm_hex', 'evm_hex', ?, 'active', NULL, now(), 'unrequested-asset-test')`,
		depositID, f.blockchainID, walletID, address)
	mustExec(t, f.db, `
		INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision)
		VALUES (?, ?, ?, 1)`, depositID, f.blockchainID, f.native)
	return address, depositID
}

func TestATokenTheCustomerDidNotAskForIsNoPayment(t *testing.T) {
	t.Parallel()
	f := seedEVMCustomers(t)
	customerC, _ := seedEtherOnlyCustomer(t, f)
	transaction := f.call(t, "0x"+strings.Repeat("c9", 32), f.stranger, []chainevm.LogObservation{
		erc20TransferLog(4, f.contract, f.stranger, customerC, 10_000_000)}, nil)
	transactionID := writeAsScanner(t, f.db, f.blockchainID, transaction, f.addressMode())
	if arriving := homeArriving(t, f.db, f.blockchainID); len(arriving) != 0 {
		t.Errorf("Home counts %v arriving for an asset nobody will credit", arriving)
	}

	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		mustExec(t, runtime, `
			INSERT INTO chain_sync_checkpoints (
				id, blockchain_id, stream, next_position, last_block_id, last_block_hash, allowlist_revision,
				version, observed_position, observed_hash, node_heads_observed_at, last_successful_scan_at,
				scanner_stale, scanner_lag
			) VALUES (?, ?, ?, ?, ?, ?, 1, 1, ?, ?, now(), now(), false, 0)`,
			uuid.New(), f.blockchainID, chainevm.Stream, transaction.Block.Position+1, transaction.Block.ID,
			transaction.Block.Hash, transaction.Block.Position, transaction.Block.Hash)
		processor, err := NewProcessor(runtime, "unrequested-asset-test")
		if err != nil {
			t.Fatal(err)
		}
		if err := processor.ProcessNext(t.Context(), f.blockchainID, chainevm.Stream); err != nil &&
			!errors.Is(err, ErrNoTransaction) {
			t.Fatalf("confirm: %v", err)
		}
	})

	var state string
	if err := f.db.Raw(`SELECT state FROM chain_transactions WHERE id = ?`, transactionID).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	store, err := repositories.NewSQLExternalAPIStore(f.db, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, getErr := store.GetTransaction(t.Context(), transactionID)
	events := transactionEvents(t, lateLinkFixture{db: f.db, transactionID: transactionID}, "")
	// The premise: confirmed, and the ledger's side credits nothing.
	if state != "confirmed" || len(events) != 0 || getErr == nil {
		t.Fatalf("the fixture is not a confirmed transfer nobody credits: state %s, %d events, getTransaction %v",
			state, len(events), getErr)
	}
	if payments := consolePayments(t, lateLinkFixture{db: f.db, transactionID: transactionID}); len(payments) != 0 {
		t.Errorf("the Payments page lists %+v, which the ledger, transaction.* and getTransaction never credit", payments)
	}
}

// One call pays C both: every read names the ether alone, and Home counts only the ether arriving.
func TestAPaymentNamesOnlyTheAssetsTheCustomerAskedFor(t *testing.T) {
	t.Parallel()
	f := seedEVMCustomers(t)
	customerC, depositC := seedEtherOnlyCustomer(t, f)
	transaction := f.call(t, "0x"+strings.Repeat("c8", 32), f.stranger, []chainevm.LogObservation{
		erc20TransferLog(4, f.contract, f.stranger, customerC, 10_000_000),
	}, []chainevm.InternalTransfer{
		{TracePath: "0", From: f.caller, To: strings.ToLower(customerC), ValueAtomic: "500000000000000000"},
	})
	transactionID := writeAsScanner(t, f.db, f.blockchainID, transaction, f.addressMode())
	if arriving, want := homeArriving(t, f.db, f.blockchainID), []string{f.native.String() + " 0.5"}; !reflect.DeepEqual(arriving, want) {
		t.Errorf("Home's arriving = %v, want only the requested ether %v", arriving, want)
	}

	reads := confirmNamed(t, f.db, f.blockchainID, chainevm.Stream, transactionID, transaction.Block)
	want := []statusOutboxWallet{{WalletID: depositC.String(), ExternalID: "customer-c3",
		Amounts: []map[string]string{{"asset_id": f.native.String(), "amount": "0.5"}}}}
	for read, got := range reads {
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s names %+v, want %+v", read, got, want)
		}
	}
}
