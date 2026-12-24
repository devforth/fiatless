package confirmationworker

import (
	"reflect"
	"strings"
	"testing"

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
)

// Customer D was created without a list: an all-assets address, with no requested row.
func seedAllAssetsCustomer(t *testing.T, f evmCustomers) (string, uuid.UUID) {
	t.Helper()
	address := common.HexToAddress("0x" + strings.Repeat("d4", 20)).Hex()
	walletID, depositID := uuid.New(), uuid.MustParse("00000000-0000-4000-8000-00000000000d")
	mustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		SELECT ?, ?, id, 4, 'm/44''/60''/0''/0/4', now(), now() FROM wallet_meta WHERE blockchain_id = ?`,
		walletID, address, f.blockchainID)
	mustExec(t, f.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, actual_address_type,
			address, status, requested_by, accepts_all_assets
		) VALUES (?, ?, ?, 'customer-d4', 'evm_hex', ?, 'active', 'all-assets-test', true)`,
		depositID, f.blockchainID, walletID, address)
	return address, depositID
}

// The token and the ether both pay D, in the event, getTransaction and the console's payments, as the writer named them.
func TestAnAllAssetsCustomerIsPaidInEveryAssetItsNetworkTakes(t *testing.T) {
	t.Parallel()
	f := seedEVMCustomers(t)
	customerD, depositD := seedAllAssetsCustomer(t, f)
	transaction := f.call(t, "0x"+strings.Repeat("d7", 32), f.stranger, []chainevm.LogObservation{
		erc20TransferLog(4, f.contract, f.stranger, customerD, 10_000_000),
	}, []chainevm.InternalTransfer{
		{TracePath: "0", From: f.caller, To: strings.ToLower(customerD), ValueAtomic: "500000000000000000"},
	})
	transactionID := writeAsScanner(t, f.db, f.blockchainID, transaction, f.addressMode())
	var named int64
	if err := f.db.Raw(`SELECT count(*) FROM chain_effects AS effect JOIN deposit_wallets AS deposit
		ON deposit.wallet_id = effect.wallet_id WHERE deposit.id = ?`, depositD).Row().Scan(&named); err != nil ||
		named != 2 {
		t.Fatalf("the writer named %d of D's effects (%v), want the token's and the ether's", named, err)
	}
	want := sortedCredits(
		namedCredit{WalletID: depositD.String(), ExternalID: "customer-d4", AssetID: f.native.String(), Amount: "0.5"},
		namedCredit{WalletID: depositD.String(), ExternalID: "customer-d4", AssetID: f.token.String(), Amount: "10"},
	)
	for read, got := range confirmNamed(t, f.db, f.blockchainID, chainevm.Stream, transactionID, transaction.Block) {
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s names %+v, want %+v", read, got, want)
		}
	}
}

// Deposits of a token turned off only stop merchants offering it: a payment of it is credited all the same.
func TestATokenPaidWithItsDepositsOffIsCredited(t *testing.T) {
	t.Parallel()
	f := seedEVMCustomers(t)
	mustExec(t, f.db, `UPDATE chain_assets SET deposit_enabled = false WHERE id = ?`, f.token)
	_, reads := f.confirm(t, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(4, f.contract, f.stranger, f.customerA, 10_000_000)}, nil)
	want := []namedCredit{{WalletID: f.depositA.String(), ExternalID: "customer-a1", AssetID: f.token.String(), Amount: "10"}}
	for read, got := range reads {
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s names %+v, want %+v", read, got, want)
		}
	}
	if posted := assetPostings(t, f.db, f.token); posted != "10 credit" {
		t.Fatalf("the ledger holds %q, want the 10", posted)
	}
}
