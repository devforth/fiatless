package confirmationworker

import (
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
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// An eip155 network: the treasury, and customers A and B asking for ether and one allowlisted token.
// Wallets keep EIP-55 and the decoder writes lower case, so only the eip155 fold matches them.
type evmCustomers struct {
	db                                       *gorm.DB
	blockchainID, native, token              uuid.UUID
	depositA, depositB, walletB              uuid.UUID
	contract, treasury, customerA, customerB string
	stranger, caller                         string
}

func seedEVMCustomers(t *testing.T) evmCustomers {
	t.Helper()
	return seedEVMCustomersOn(t, "11155111")
}

// As seedEVMCustomers, on the eip155 chain reference given: "97" is BSC testnet, through the same EVM path.
func seedEVMCustomersOn(t *testing.T, reference string) evmCustomers {
	t.Helper()
	address := func(fill string) string { return common.HexToAddress("0x" + strings.Repeat(fill, 20)).Hex() }
	f := evmCustomers{
		db: testutil.NewPostgresDB(t), blockchainID: uuid.New(), walletB: uuid.New(),
		depositA: uuid.MustParse("00000000-0000-4000-8000-00000000000a"),
		depositB: uuid.MustParse("00000000-0000-4000-8000-00000000000b"),
		contract: "0x1212121212121212121212121212121212121212",
		treasury: address("70"), customerA: address("a1"), customerB: address("b2"),
		stranger: "0x" + strings.Repeat("5e", 20), caller: "0x" + strings.Repeat("c0", 20),
	}
	db, chainID, coinID := f.db, uuid.New(), uuid.New()
	suffix := f.blockchainID.String()[:8]
	f.native = provisioning.DeriveCanonicalAssetID(f.blockchainID, "native")
	f.token = provisioning.DeriveCanonicalAssetID(f.blockchainID, "evm:erc20:"+f.contract)
	mustExec(t, db, `INSERT INTO coins (id, code, name, symbol, is_active) VALUES (?, ?, 'Ether', 'ETH', true)`,
		coinID, "eth-"+suffix)
	mustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Ethereum', 'ETH', ?, true)`, chainID, "eth-"+suffix, coinID)
	mustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'Own spend test', 'ETH', 'testnet')`, f.blockchainID, chainID)
	// Provisioning keeps a revision that exists, so revision 1 lists the token too.
	mustExec(t, db, `
		INSERT INTO asset_allowlist_revisions (
			blockchain_id, revision, manifest, asset_count, content_hash, created_by, activated_at
		) VALUES (?, 1, jsonb_build_array(jsonb_build_object('asset_id', ?::text),
		          jsonb_build_object('asset_id', ?::text)), 2, ?, 'own-spend-test', now())`,
		f.blockchainID, f.native, f.token, "sha256:own-spend-"+suffix)
	if err := provisioning.Seed(t.Context(), db, []provisioning.Network{{
		BlockchainID: f.blockchainID, Namespace: "eip155", Reference: reference, NativeDecimals: 18,
		RequiredConfirmations: 1, ProvisioningReason: "own spend test", VerificationSource: "test",
	}}, "own-spend-test"); err != nil {
		t.Fatalf("provision the network: %v", err)
	}
	mustExec(t, db, `
		INSERT INTO chain_assets (
			id, blockchain_id, coin_id, asset_key, standard, amount_model, decimals, identity, registered_revision
		) VALUES (?, ?, ?, ?, 'evm_erc20', 'atomic_integer', 6, jsonb_build_object('contract_address', ?::text), 1)`,
		f.token, f.blockchainID, coinID, "evm:erc20:"+f.contract, f.contract)
	mustExec(t, db, `
		INSERT INTO chain_asset_states (
			chain_asset_id, blockchain_id, state, deposit_enabled, withdraw_enabled, allowlist_revision,
			verified_position, verification
		) VALUES (?, ?, 'active', true, true, 1, 0, '{"source": "test"}')`, f.token, f.blockchainID)

	metaID := uuid.New()
	mustExec(t, db, `INSERT INTO wallet_meta (id, main_wallet, blockchain_id) VALUES (?, ?, ?)`,
		metaID, f.treasury, f.blockchainID)
	for index, wallet := range []struct {
		id      uuid.UUID
		address string
		deposit uuid.UUID
	}{{uuid.New(), f.treasury, uuid.Nil}, {uuid.New(), f.customerA, f.depositA}, {f.walletB, f.customerB, f.depositB}} {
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
			wallet.deposit, f.blockchainID, wallet.id, "customer-"+strings.ToLower(wallet.address[2:4]), wallet.address)
		for _, asset := range []uuid.UUID{f.native, f.token} {
			mustExec(t, db, `
				INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision)
				VALUES (?, ?, ?, 1)`, wallet.deposit, f.blockchainID, asset)
		}
	}
	return f
}

func evmTopic(address string) string {
	return "0x" + strings.Repeat("0", 24) + strings.ToLower(address[2:])
}

// A Transfer log; contract need not be allowlisted.
func erc20TransferLog(index uint64, contract, from, to string, atomic int64) chainevm.LogObservation {
	return chainevm.LogObservation{ContractAddress: contract, LogIndex: index,
		Topics: []string{chainevm.ERC20TransferTopic, evmTopic(from), evmTopic(to)},
		Data:   fmt.Sprintf("0x%064x", big.NewInt(atomic))}
}

// A call from from, through the real decoder, then confirmAndName.
func (f evmCustomers) confirm(
	t *testing.T, from string, logs []chainevm.LogObservation, internal []chainevm.InternalTransfer,
) (uuid.UUID, map[string][]statusOutboxWallet) {
	t.Helper()
	return confirmAndName(t, f.db, f.blockchainID, chainevm.Stream,
		f.call(t, "0x"+strings.Repeat("ab", 32), from, logs, internal), f.addressMode())
}

func (f evmCustomers) addressMode() canonical.Option {
	return canonical.WithAddressMode(f.blockchainID, canonical.AddressCaseInsensitive)
}

// The call from from in a new canonical block at position 100, decoded by the real decoder.
func (f evmCustomers) call(
	t *testing.T, blockHash, from string, logs []chainevm.LogObservation, internal []chainevm.InternalTransfer,
) canonical.Transaction {
	t.Helper()
	const position = 100
	blockID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status, finality)
		VALUES (?, ?, ?, ?, ?, now(), 'canonical', 'provisional')`,
		blockID, f.blockchainID, position, blockHash, "0x"+strings.Repeat("cd", 32))

	decoder, err := chainevm.NewDecoder(chainevm.Asset{ChainAssetID: f.native, Decimals: 18},
		map[string]chainevm.Asset{f.contract: {ChainAssetID: f.token, Decimals: 6}})
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decoder.Decode(chainevm.Observation{
		TxHash: "0x" + strings.Repeat("e1", 32), BlockHash: blockHash, BlockNumber: position,
		From: from, To: new(f.caller), ValueAtomic: "0", FeeAtomic: "21000000000000", Input: "0x", Succeeded: true,
		Logs: logs, InternalTransfers: internal,
	})
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	eventTime := time.Now().UTC().Truncate(time.Microsecond)
	transaction, err := scan.CanonicalTransaction(decoded, &blockID, &eventTime, blockHash)
	if err != nil {
		t.Fatal(err)
	}
	return transaction
}

// The scanner's reorg: the transaction reverts, its events orphan and its block leaves the canonical chain.
func (f evmCustomers) reorg(t *testing.T, transactionID uuid.UUID, blockHash string) {
	t.Helper()
	revertThroughTheScanner(t, lateLinkFixture{db: f.db, transactionID: transactionID})
	mustExec(t, f.db, `UPDATE chain_blocks SET status = 'orphaned' WHERE blockchain_id = ? AND block_hash = ?`,
		f.blockchainID, blockHash)
}

// A stranger's call pays customers A and B in ether (traced) and an allowlisted token, and one Transfer log moves a
// token out of B. B still nets +4, so none of our wallets ends it with less and both customers are named.
func TestAStrangersCallThatMovesACustomersTokenNamesTheCustomersItPays(t *testing.T) {
	t.Parallel()
	f := seedEVMCustomers(t)
	lower := strings.ToLower
	transactionID, reads := f.confirm(t, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(3, f.contract, f.stranger, f.customerA, 10_000_000),
		erc20TransferLog(4, f.contract, f.stranger, f.customerB, 5_000_000),
		erc20TransferLog(5, f.contract, f.stranger, f.customerA, 2_500_000),
		erc20TransferLog(6, f.contract, f.stranger, f.customerA, 0),
		erc20TransferLog(7, "0x"+strings.Repeat("99", 20), f.stranger, f.customerA, 777),
		erc20TransferLog(8, f.contract, f.customerB, f.stranger, 1_000_000),
		{ContractAddress: f.contract, LogIndex: 9, Data: "0x", Topics: []string{
			chainevm.ERC20TransferTopic, evmTopic(f.stranger), evmTopic(f.customerA), fmt.Sprintf("0x%064x", 1)}},
	}, []chainevm.InternalTransfer{
		{TracePath: "0", From: f.caller, To: lower(f.customerA), ValueAtomic: "1000000000000000000"},
		{TracePath: "1", From: f.caller, To: lower(f.customerA), ValueAtomic: "500000000000000000"},
		{TracePath: "2", From: f.caller, To: lower(f.customerB), ValueAtomic: "250000000000000000"},
		{TracePath: "3", From: f.caller, To: lower(f.treasury), ValueAtomic: "300000000000000000"},
	})

	// The premise: an outsider signed it, and the one log out of B is a debit at B's wallet.
	var premise struct {
		Sender string `gorm:"column:sender_address"`
		State  string `gorm:"column:state"`
		Debits int    `gorm:"column:debits"`
	}
	if err := f.db.Raw(`
		SELECT payment.sender_address, payment.state,
		       (SELECT count(*) FROM chain_effects AS effect JOIN chain_events AS event ON event.id = effect.event_id
		         WHERE event.chain_transaction_id = payment.id AND effect.wallet_id = ? AND effect.amount < 0) AS debits
		  FROM chain_transactions AS payment WHERE payment.id = ?`, f.walletB, transactionID).Scan(&premise).Error; err != nil {
		t.Fatal(err)
	}
	if premise.Sender != f.stranger || premise.State != "confirmed" || premise.Debits != 1 {
		t.Fatalf("the fixture is not a stranger's confirmed call with one debit at B: %+v", premise)
	}

	amounts := func(ether, tokens string) []map[string]string {
		list := []map[string]string{
			{"asset_id": f.native.String(), "amount": ether}, {"asset_id": f.token.String(), "amount": tokens},
		}
		slices.SortFunc(list, func(a, b map[string]string) int { return strings.Compare(a["asset_id"], b["asset_id"]) })
		return list
	}
	want := []statusOutboxWallet{
		{WalletID: f.depositA.String(), ExternalID: "customer-a1", Amounts: amounts("1.5", "12.5")},
		{WalletID: f.depositB.String(), ExternalID: "customer-b2", Amounts: amounts("0.25", "4")},
	}
	for read, got := range reads {
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s names %+v, want %+v", read, got, want)
		}
	}
}

// A stranger's call that leaves one of our wallets with less of an asset pays no customer in that asset: money
// that was already ours, or already credited to a customer, would otherwise be credited again.
func TestAStrangersCallThatTakesFromOurWalletsPaysNoCustomerInThatAsset(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		logs     func(f evmCustomers) []chainevm.LogObservation
		internal func(f evmCustomers) []chainevm.InternalTransfer
		// What each of our wallets nets, before any own-spend rule: "address asset amount".
		nets func(f evmCustomers) []string
		want func(f evmCustomers) []statusOutboxWallet
	}{
		{
			name: "an issuer's forced transfer out of the treasury into customer B",
			logs: func(f evmCustomers) []chainevm.LogObservation {
				return []chainevm.LogObservation{erc20TransferLog(3, f.contract, f.treasury, f.customerB, 7_000_000)}
			},
			nets: func(f evmCustomers) []string {
				return []string{f.customerB + " " + f.token.String() + " 7", f.treasury + " " + f.token.String() + " -7"}
			},
		},
		{
			name: "a move from customer B's address into customer A's, which B was credited for when it paid in",
			logs: func(f evmCustomers) []chainevm.LogObservation {
				return []chainevm.LogObservation{erc20TransferLog(3, f.contract, f.customerB, f.customerA, 7_000_000)}
			},
			nets: func(f evmCustomers) []string {
				return []string{f.customerA + " " + f.token.String() + " 7", f.customerB + " " + f.token.String() + " -7"}
			},
		},
		{
			name: "a drain of 3 from the treasury that pays customer A 2",
			logs: func(f evmCustomers) []chainevm.LogObservation {
				return []chainevm.LogObservation{
					erc20TransferLog(3, f.contract, f.treasury, f.stranger, 3_000_000),
					erc20TransferLog(4, f.contract, f.stranger, f.customerA, 2_000_000),
				}
			},
			nets: func(f evmCustomers) []string {
				return []string{f.customerA + " " + f.token.String() + " 2", f.treasury + " " + f.token.String() + " -3"}
			},
		},
		{
			name: "a drain of the treasury's token that pays customer A in ether",
			logs: func(f evmCustomers) []chainevm.LogObservation {
				return []chainevm.LogObservation{erc20TransferLog(3, f.contract, f.treasury, f.stranger, 3_000_000)}
			},
			internal: func(f evmCustomers) []chainevm.InternalTransfer {
				return []chainevm.InternalTransfer{
					{TracePath: "0", From: f.caller, To: strings.ToLower(f.customerA), ValueAtomic: "500000000000000000"}}
			},
			nets: func(f evmCustomers) []string {
				return []string{f.customerA + " " + f.native.String() + " 0.5", f.treasury + " " + f.token.String() + " -3"}
			},
			want: func(f evmCustomers) []statusOutboxWallet {
				return []statusOutboxWallet{{WalletID: f.depositA.String(), ExternalID: "customer-a1",
					Amounts: []map[string]string{{"asset_id": f.native.String(), "amount": "0.5"}}}}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := seedEVMCustomers(t)
			var internal []chainevm.InternalTransfer
			if tc.internal != nil {
				internal = tc.internal(f)
			}
			transactionID, reads := f.confirm(t, f.stranger, tc.logs(f), internal)

			var premise struct {
				Sender string `gorm:"column:sender_address"`
				State  string `gorm:"column:state"`
			}
			if err := f.db.Raw(`SELECT sender_address, state FROM chain_transactions WHERE id = ?`,
				transactionID).Scan(&premise).Error; err != nil {
				t.Fatal(err)
			}
			want := tc.nets(f)
			slices.Sort(want)
			if nets := walletNets(t, f.db, transactionID); premise.Sender != f.stranger || premise.State != "confirmed" ||
				!reflect.DeepEqual(nets, want) {
				t.Fatalf("the fixture is not a stranger's confirmed call netting %v at our wallets: %+v, %v", want, premise, nets)
			}

			var named []statusOutboxWallet
			if tc.want != nil {
				named = tc.want(f)
			}
			for read, got := range reads {
				if !reflect.DeepEqual(got, named) {
					t.Errorf("%s names %+v, want %+v", read, got, named)
				}
			}
		})
	}
}

// The transaction's token events by status: a re-inclusion at other log indexes keeps the old ones, orphaned.
func (f evmCustomers) tokenEvents(t *testing.T, transactionID uuid.UUID) map[string]int {
	t.Helper()
	var rows []struct {
		Status string `gorm:"column:status"`
		Count  int    `gorm:"column:count"`
	}
	if err := f.db.Raw(`
		SELECT status, count(*) AS count FROM chain_events
		 WHERE chain_transaction_id = ? AND event_key LIKE '%:erc20:%' GROUP BY status`,
		transactionID).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	events := map[string]int{}
	for _, row := range rows {
		events[row.Status] = row.Count
	}
	return events
}

// A reorg re-includes a stranger's call at other log indexes, re-executed: it paid the treasury before and takes from
// it now. The orphaned events must not offset the live net, or customer A is named again.
func TestAReincludedCallIsJudgedByItsLiveEventsOnly(t *testing.T) {
	t.Parallel()
	f := seedEVMCustomers(t)
	orphanedBlock, liveBlock := "0x"+strings.Repeat("ab", 32), "0x"+strings.Repeat("ba", 32)
	paidA := []statusOutboxWallet{{WalletID: f.depositA.String(), ExternalID: "customer-a1",
		Amounts: []map[string]string{{"asset_id": f.token.String(), "amount": "2"}}}}
	transactionID, reads := f.confirm(t, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(3, f.contract, f.stranger, f.treasury, 3_000_000),
		erc20TransferLog(4, f.contract, f.stranger, f.customerA, 2_000_000),
	}, nil)
	for read, got := range reads {
		if !reflect.DeepEqual(got, paidA) {
			t.Fatalf("the first inclusion pays the treasury, yet %s names %+v, want %+v", read, got, paidA)
		}
	}

	f.reorg(t, transactionID, orphanedBlock)
	live := f.call(t, liveBlock, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(7, f.contract, f.treasury, f.stranger, 3_000_000),
		erc20TransferLog(8, f.contract, f.stranger, f.customerA, 2_000_000),
	}, nil)
	again := writeAsScanner(t, f.db, f.blockchainID, live, f.addressMode())
	if events := f.tokenEvents(t, transactionID); again != transactionID ||
		!reflect.DeepEqual(events, map[string]int{"orphaned": 2, "canonical": 2}) {
		t.Fatalf("the fixture is not one transaction re-included at other log indexes: %s then %s, %v",
			transactionID, again, events)
	}
	// Pending again, it is judged by its live events, not by the verdict the first confirmation stored.
	pending := lateLinkFixture{db: f.db, transactionID: transactionID}
	if got, named := consolePayments(t, pending), getTransactionRecord(t, pending).Wallets; got != nil || named != nil {
		t.Errorf("the pending re-inclusion is listed as %+v and named as %+v, want no one", got, named)
	}
	for read, got := range confirmNamed(t, f.db, f.blockchainID, chainevm.Stream, transactionID, live.Block) {
		if got != nil {
			t.Errorf("%s names %+v, want no one: the live inclusion takes 3 from the treasury", read, got)
		}
	}
	// Its confirmation restated the verdict the readers ask by key.
	var stored []bool
	if err := f.db.Raw(`SELECT sent_by_own_wallet FROM own_spend_verdicts WHERE chain_transaction_id = ?
	                     AND chain_asset_id = ?`, transactionID, f.token).Scan(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(stored, []bool{true}) {
		t.Errorf("the stored verdict after the re-inclusion confirmed = %v, want [true]", stored)
	}
	want := []string{f.customerA + " " + f.token.String() + " 2", f.treasury + " " + f.token.String() + " -3"}
	slices.Sort(want)
	if nets := walletNets(t, f.db, transactionID); !reflect.DeepEqual(nets, want) {
		t.Errorf("wallet_transactions nets %v, want the live inclusion's %v", nets, want)
	}
}

// A deposit re-included at another log index keeps its orphaned event: every read, Home's arriving sum too, counts 10.
func TestAReincludedTokenDepositIsCountedOnce(t *testing.T) {
	t.Parallel()
	f := seedEVMCustomers(t)
	orphanedBlock, liveBlock := "0x"+strings.Repeat("ab", 32), "0x"+strings.Repeat("ba", 32)
	transactionID, _ := f.confirm(t, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(3, f.contract, f.stranger, f.customerA, 10_000_000)}, nil)
	f.reorg(t, transactionID, orphanedBlock)
	live := f.call(t, liveBlock, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(5, f.contract, f.stranger, f.customerA, 10_000_000)}, nil)
	if again := writeAsScanner(t, f.db, f.blockchainID, live, f.addressMode()); again != transactionID ||
		!reflect.DeepEqual(f.tokenEvents(t, transactionID), map[string]int{"orphaned": 1, "canonical": 1}) {
		t.Fatalf("the fixture is not one deposit re-included at another log index: %s then %s, %v",
			transactionID, again, f.tokenEvents(t, transactionID))
	}

	// Home's query, as the console's role.
	testutil.WithPostgresRole(t, f.db, testutil.PostgresAdminRole, func(console *gorm.DB) {
		var arriving string
		if err := console.Raw(`
			SELECT COALESCE(trim_scale(sum(amount))::text, 'none') FROM customer_payments
			 WHERE blockchain_id = ? AND state IN ('detected', 'confirming')`, f.blockchainID).Scan(&arriving).Error; err != nil {
			t.Fatal(err)
		}
		if arriving != "10" {
			t.Errorf("Home's arriving sum = %s, want 10", arriving)
		}
	})

	reads := confirmNamed(t, f.db, f.blockchainID, chainevm.Stream, transactionID, live.Block)
	// Else the event read would be the first inclusion's, which names the same 10.
	if confirmed := transactionEvents(t, lateLinkFixture{db: f.db, transactionID: transactionID},
		"transaction.confirmed"); len(confirmed) != 2 {
		t.Fatalf("transaction.confirmed events = %d, want one per inclusion", len(confirmed))
	}
	want := []statusOutboxWallet{{WalletID: f.depositA.String(), ExternalID: "customer-a1",
		Amounts: []map[string]string{{"asset_id": f.token.String(), "amount": "10"}}}}
	for read, got := range reads {
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s names %+v, want %+v", read, got, want)
		}
	}
	nets, wantNets := walletNets(t, f.db, transactionID), []string{f.customerA + " " + f.token.String() + " 10"}
	if !reflect.DeepEqual(nets, wantNets) {
		t.Errorf("wallet_transactions nets %v, want %v", nets, wantNets)
	}
}
