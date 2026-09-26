package confirmationworker

import (
	"encoding/json"
	"fmt"
	"math/big"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A stranger's call pays customers A and B in ether (traced) and an allowlisted token, and one Transfer log moves a
// token out of B. A signer decides own spend where there is one, so the debit at B hides neither customer.
func TestAStrangersCallThatMovesACustomersTokenNamesTheCustomersItPays(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID, chainID, coinID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	const contract = "0x1212121212121212121212121212121212121212"
	native := provisioning.DeriveCanonicalAssetID(blockchainID, "native")
	token := provisioning.DeriveCanonicalAssetID(blockchainID, "evm:erc20:"+contract)
	mustExec(t, db, `INSERT INTO coins (id, code, name, symbol, is_active) VALUES (?, ?, 'Ether', 'ETH', true)`,
		coinID, "eth-"+suffix)
	mustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Ethereum', 'ETH', ?, true)`, chainID, "eth-"+suffix, coinID)
	mustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'Own spend test', 'ETH', 'testnet')`, blockchainID, chainID)
	// Provisioning keeps a revision that exists, so revision 1 lists the token too.
	mustExec(t, db, `
		INSERT INTO asset_allowlist_revisions (
			blockchain_id, revision, manifest, asset_count, content_hash, created_by, activated_at
		) VALUES (?, 1, jsonb_build_array(jsonb_build_object('asset_id', ?::text),
		          jsonb_build_object('asset_id', ?::text)), 2, ?, 'own-spend-test', now())`,
		blockchainID, native, token, "sha256:own-spend-"+suffix)
	if err := provisioning.Seed(t.Context(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "eip155", Reference: "11155111", NativeDecimals: 18,
		RequiredConfirmations: 1, ProvisioningReason: "own spend test", VerificationSource: "test",
	}}, "own-spend-test"); err != nil {
		t.Fatalf("provision the network: %v", err)
	}
	mustExec(t, db, `
		INSERT INTO chain_assets (
			id, blockchain_id, coin_id, asset_key, standard, amount_model, decimals, identity, registered_revision
		) VALUES (?, ?, ?, ?, 'evm_erc20', 'atomic_integer', 6, jsonb_build_object('contract_address', ?::text), 1)`,
		token, blockchainID, coinID, "evm:erc20:"+contract, contract)
	mustExec(t, db, `
		INSERT INTO chain_asset_states (
			chain_asset_id, blockchain_id, state, deposit_enabled, withdraw_enabled, allowlist_revision,
			verified_position, verification
		) VALUES (?, ?, 'active', true, true, 1, 0, '{"source": "test"}')`, token, blockchainID)

	// Wallets keep EIP-55 and the decoder writes lower case, so only the eip155 fold matches them.
	address := func(fill string) string { return common.HexToAddress("0x" + strings.Repeat(fill, 20)).Hex() }
	treasury, customerA, customerB := address("70"), address("a1"), address("b2")
	stranger, caller := "0x"+strings.Repeat("5e", 20), "0x"+strings.Repeat("c0", 20)
	metaID, walletB := uuid.New(), uuid.New()
	depositA := uuid.MustParse("00000000-0000-4000-8000-00000000000a")
	depositB := uuid.MustParse("00000000-0000-4000-8000-00000000000b")
	mustExec(t, db, `INSERT INTO wallet_meta (id, main_wallet, blockchain_id) VALUES (?, ?, ?)`,
		metaID, treasury, blockchainID)
	for index, wallet := range []struct {
		id      uuid.UUID
		address string
		deposit uuid.UUID
	}{{uuid.New(), treasury, uuid.Nil}, {uuid.New(), customerA, depositA}, {walletB, customerB, depositB}} {
		mustExec(t, db, `
			INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, now(), now())`,
			wallet.id, wallet.address, metaID, index, fmt.Sprintf("m/44'/60'/0'/0/%d", index))
		if wallet.deposit == uuid.Nil {
			continue
		}
		mustExec(t, db, `
			INSERT INTO deposit_wallets (
				id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type,
				address, status, next_attempt_at, completed_at, requested_by
			) VALUES (?, ?, ?, ?, 'evm_hex', 'evm_hex', ?, 'active', NULL, now(), 'own-spend-test')`,
			wallet.deposit, blockchainID, wallet.id, "customer-"+strings.ToLower(wallet.address[2:4]), wallet.address)
		for _, asset := range []uuid.UUID{native, token} {
			mustExec(t, db, `
				INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision)
				VALUES (?, ?, ?, 1)`, wallet.deposit, blockchainID, asset)
		}
	}

	const position = 100
	blockHash := "0x" + strings.Repeat("ab", 32)
	blockID := uuid.New()
	mustExec(t, db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status, finality)
		VALUES (?, ?, ?, ?, ?, now(), 'canonical', 'provisional')`,
		blockID, blockchainID, position, blockHash, "0x"+strings.Repeat("cd", 32))

	decoder, err := chainevm.NewDecoder(chainevm.Asset{ChainAssetID: native, Decimals: 18},
		map[string]chainevm.Asset{contract: {ChainAssetID: token, Decimals: 6}})
	if err != nil {
		t.Fatal(err)
	}
	topic := func(address string) string { return "0x" + strings.Repeat("0", 24) + strings.ToLower(address[2:]) }
	word := func(atomic int64) string { return fmt.Sprintf("0x%064x", big.NewInt(atomic)) }
	transfer := func(index uint64, contract, from, to string, atomic int64) chainevm.LogObservation {
		return chainevm.LogObservation{ContractAddress: contract, LogIndex: index,
			Topics: []string{chainevm.ERC20TransferTopic, topic(from), topic(to)}, Data: word(atomic)}
	}
	lower := strings.ToLower
	decoded, err := decoder.Decode(chainevm.Observation{
		TxHash: "0x" + strings.Repeat("e1", 32), BlockHash: blockHash, BlockNumber: position,
		From: stranger, To: new(caller), ValueAtomic: "0", FeeAtomic: "21000000000000", Input: "0x", Succeeded: true,
		Logs: []chainevm.LogObservation{
			transfer(3, contract, stranger, customerA, 10_000_000),
			transfer(4, contract, stranger, customerB, 5_000_000),
			transfer(5, contract, stranger, customerA, 2_500_000),
			transfer(6, contract, stranger, customerA, 0),
			transfer(7, "0x"+strings.Repeat("99", 20), stranger, customerA, 777),
			transfer(8, contract, customerB, stranger, 1_000_000),
			{ContractAddress: contract, LogIndex: 9, Data: "0x",
				Topics: []string{chainevm.ERC20TransferTopic, topic(stranger), topic(customerA), word(1)}},
		},
		InternalTransfers: []chainevm.InternalTransfer{
			{TracePath: "0", From: caller, To: lower(customerA), ValueAtomic: "1000000000000000000"},
			{TracePath: "1", From: caller, To: lower(customerA), ValueAtomic: "500000000000000000"},
			{TracePath: "2", From: caller, To: lower(customerB), ValueAtomic: "250000000000000000"},
			{TracePath: "3", From: caller, To: lower(treasury), ValueAtomic: "300000000000000000"},
		},
	})
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	eventTime := time.Now().UTC().Truncate(time.Microsecond)
	transaction, err := scan.CanonicalTransaction(decoded, &blockID, &eventTime, blockHash)
	if err != nil {
		t.Fatal(err)
	}

	var rest []statusOutboxWallet
	var transactionID uuid.UUID
	// Written, confirmed and read as the role that does all three in production.
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		writer, err := canonical.NewWriter(runtime, canonical.WithAddressMode(blockchainID, canonical.AddressCaseInsensitive))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write(t.Context(), canonical.Batch{
			BlockchainID: blockchainID, AllowlistRevision: 1, Source: models.ChainEventSourceNode,
			Provider: "own-spend:test", Status: models.ChainEventStatusCanonical,
			Finality: models.ChainFinalityProvisional, ObservedAt: eventTime,
			ObservationMeta: []byte(`{"rpc":"own-spend"}`), Transactions: []canonical.Transaction{transaction},
		}); err != nil {
			t.Fatalf("write the transaction: %v", err)
		}
		if err := runtime.Raw(`SELECT id FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`,
			blockchainID, transaction.TxHash).Row().Scan(&transactionID); err != nil {
			t.Fatalf("load the transaction: %v", err)
		}
		mustExec(t, runtime, `
			INSERT INTO chain_sync_checkpoints (
				id, blockchain_id, stream, next_position, last_block_id, last_block_hash, allowlist_revision,
				version, observed_position, observed_hash, node_heads_observed_at, last_successful_scan_at,
				scanner_stale, scanner_lag
			) VALUES (?, ?, ?, ?, ?, ?, 1, 1, ?, ?, now(), now(), false, 0)`,
			uuid.New(), blockchainID, chainevm.Stream, position+1, blockID, blockHash, position, blockHash)
		processor, err := NewProcessor(runtime, "own-spend-test")
		if err != nil {
			t.Fatal(err)
		}
		if err := processor.ProcessNext(t.Context(), blockchainID, chainevm.Stream); err != nil {
			t.Fatalf("confirm the transaction: %v", err)
		}
		store, err := repositories.NewSQLExternalAPIStore(runtime, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		record, err := store.GetTransaction(t.Context(), transactionID)
		if err != nil {
			t.Fatalf("getTransaction: %v", err)
		}
		rest = restWallets(record)
	})

	// The premise: an outsider signed it, and the one log out of B is a debit at B's wallet.
	var premise struct {
		Sender string `gorm:"column:sender_address"`
		State  string `gorm:"column:state"`
		Debits int    `gorm:"column:debits"`
	}
	if err := db.Raw(`
		SELECT payment.sender_address, payment.state,
		       (SELECT count(*) FROM chain_effects AS effect JOIN chain_events AS event ON event.id = effect.event_id
		         WHERE event.chain_transaction_id = payment.id AND effect.wallet_id = ? AND effect.amount < 0) AS debits
		  FROM chain_transactions AS payment WHERE payment.id = ?`, walletB, transactionID).Scan(&premise).Error; err != nil {
		t.Fatal(err)
	}
	if premise.Sender != stranger || premise.State != "confirmed" || premise.Debits != 1 {
		t.Fatalf("the fixture is not a stranger's confirmed call with one debit at B: %+v", premise)
	}

	amounts := func(ether, tokens string) []map[string]string {
		list := []map[string]string{
			{"asset_id": native.String(), "amount": ether}, {"asset_id": token.String(), "amount": tokens},
		}
		slices.SortFunc(list, func(a, b map[string]string) int { return strings.Compare(a["asset_id"], b["asset_id"]) })
		return list
	}
	want := []statusOutboxWallet{
		{WalletID: depositA.String(), ExternalID: "customer-a1", Amounts: amounts("1.5", "12.5")},
		{WalletID: depositB.String(), ExternalID: "customer-b2", Amounts: amounts("0.25", "4")},
	}
	fixture := lateLinkFixture{db: db, transactionID: transactionID}
	var event []statusOutboxWallet
	if raw, named := confirmedEventPayload(t, fixture)["wallets"]; named {
		if err := json.Unmarshal(raw, &event); err != nil {
			t.Fatalf("transaction.confirmed wallets %s: %v", raw, err)
		}
	}
	for read, got := range map[string][]statusOutboxWallet{
		"transaction.confirmed": event,
		"getTransaction":        rest,
		"customer_payments":     consolePayments(t, fixture),
	} {
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s names %+v, want %+v", read, got, want)
		}
	}
}
