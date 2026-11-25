package confirmationworker

import (
	"bytes"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/chainsync/scan"
	chaintron "fiatless/internal/chainsync/tron"
	"fiatless/internal/models"
	"fiatless/internal/ops"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
	tronaddress "fiatless/pkg/blockchains/tron/address"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A base58check address made of one repeated byte, and its TVM topic.
func tronAddress(t *testing.T, fill byte) (string, string) {
	t.Helper()
	parsed, err := tronaddress.NewTronAddressFromBytes(append([]byte{0x41}, bytes.Repeat([]byte{fill}, 20)...))
	if err != nil {
		t.Fatal(err)
	}
	return parsed.String(), "0x" + strings.Repeat("0", 24) + strings.Repeat(fmt.Sprintf("%02x", fill), 20)
}

// A Tron network: the treasury, T1 that asked for the token only (a USDT invoice) and T2 that asked for TRX only.
// Addresses are base58check and case significant, matched exactly.
type tronUnrequested struct {
	db                          *gorm.DB
	blockchainID, native, token uuid.UUID
	contract, treasury          string
	stranger, strangerTopic     string
	addresses, topics           map[string]string
	customers, wallets          map[string]uuid.UUID
	decoder                     *chaintron.Decoder
}

func seedTronUnrequested(t *testing.T) tronUnrequested {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	f := tronUnrequested{db: db, blockchainID: uuid.New(), addresses: map[string]string{}, topics: map[string]string{},
		customers: map[string]uuid.UUID{}, wallets: map[string]uuid.UUID{}}
	chainID, coinID := uuid.New(), uuid.New()
	suffix := f.blockchainID.String()[:8]
	f.native = provisioning.DeriveCanonicalAssetID(f.blockchainID, "native")
	f.contract, _ = tronAddress(t, 0x7c)
	f.token = provisioning.DeriveCanonicalAssetID(f.blockchainID, "tron:trc20:"+f.contract)
	f.treasury, _ = tronAddress(t, 0x70)
	f.stranger, f.strangerTopic = tronAddress(t, 0x5e)
	mustExec(t, db, `INSERT INTO coins (id, code, name, symbol, is_active) VALUES (?, ?, 'Tronix', 'TRX', true)`,
		coinID, "trx-"+suffix)
	mustExec(t, db, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
	                 VALUES (?, ?, 'Tron', 'TRX', ?, true)`, chainID, "tron-"+suffix, coinID)
	mustExec(t, db, `INSERT INTO blockchains (id, chain_id, name, symbol, network) VALUES (?, ?, 'Tron', 'TRX', ?)`,
		f.blockchainID, chainID, string(models.TronTestnetNile))
	mustExec(t, db, `
		INSERT INTO asset_allowlist_revisions (
			blockchain_id, revision, manifest, asset_count, content_hash, created_by, activated_at
		) VALUES (?, 1, jsonb_build_array(jsonb_build_object('asset_id', ?::text),
		          jsonb_build_object('asset_id', ?::text)), 2, ?, 'unrequested-tron-test', now())`,
		f.blockchainID, f.native, f.token, "sha256:unrequested-tron-"+suffix)
	if err := provisioning.Seed(t.Context(), db, []provisioning.Network{{
		BlockchainID: f.blockchainID, Namespace: "tron", Reference: "0xcd8690dc", NativeDecimals: 6,
		RequiredConfirmations: 1, ProvisioningReason: "unrequested tron test", VerificationSource: "test",
	}}, "unrequested-tron-test"); err != nil {
		t.Fatalf("provision the network: %v", err)
	}
	mustExec(t, db, `
		INSERT INTO chain_assets (
			id, blockchain_id, coin_id, asset_key, standard, amount_model, decimals, identity, registered_revision
		) VALUES (?, ?, ?, ?, 'tron_trc20', 'atomic_integer', 6, jsonb_build_object('contract_address', ?::text), 1)`,
		f.token, f.blockchainID, coinID, "tron:trc20:"+f.contract, f.contract)
	mustExec(t, db, `
		INSERT INTO chain_asset_states (
			chain_asset_id, blockchain_id, state, deposit_enabled, withdraw_enabled, allowlist_revision,
			verified_position, verification
		) VALUES (?, ?, 'active', true, true, 1, 0, '{"source": "test"}')`, f.token, f.blockchainID)
	metaID := uuid.New()
	mustExec(t, db, `INSERT INTO wallet_meta (id, main_wallet, blockchain_id) VALUES (?, ?, ?)`, metaID, f.treasury,
		f.blockchainID)
	for index, customer := range []struct {
		name      string
		fill      byte
		requested uuid.UUID
	}{{"treasury", 0x70, uuid.Nil}, {"t1", 0x71, f.token}, {"t2", 0x72, f.native}} {
		address, topic := tronAddress(t, customer.fill)
		walletID := uuid.New()
		mustExec(t, db, `
			INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, now(), now())`, walletID, address, metaID, index,
			fmt.Sprintf("m/44'/195'/0'/0/%d", index))
		f.addresses[customer.name], f.topics[customer.name], f.wallets[customer.name] = address, topic, walletID
		if customer.requested == uuid.Nil {
			continue
		}
		depositID := uuid.New()
		// Its history walked: an accept waits for that.
		mustExec(t, db, `
			INSERT INTO deposit_wallets (
				id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type, address,
				status, next_attempt_at, completed_at, requested_by, history_sync_status, history_sync_completed_at
			) VALUES (?, ?, ?, ?, 'tron_base58check', 'tron_base58check', ?, 'active', NULL, now(), 'tron-test',
			          'completed', now())`,
			depositID, f.blockchainID, walletID, "customer-"+customer.name, address)
		mustExec(t, db, `
			INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision)
			VALUES (?, ?, ?, 1)`, depositID, f.blockchainID, customer.requested)
		f.customers[customer.name] = depositID
	}
	decoder, err := chaintron.NewDecoder(chaintron.Asset{ChainAssetID: f.native, Decimals: 6},
		map[string]chaintron.Asset{f.contract: {ChainAssetID: f.token, Decimals: 6}})
	if err != nil {
		t.Fatal(err)
	}
	f.decoder = decoder
	return f
}

// The transaction from signed at position, decoded, written as the scanner and confirmed, as the runtime role.
func (f tronUnrequested) confirm(t *testing.T, position int64, from string, observation chaintron.Observation) uuid.UUID {
	t.Helper()
	transactionID := f.write(t, position, from, observation)
	f.drain(t, position)
	return transactionID
}

// The same, left unconfirmed.
func (f tronUnrequested) write(t *testing.T, position int64, from string, observation chaintron.Observation) uuid.UUID {
	t.Helper()
	blockHash, blockID := fmt.Sprintf("%064x", position+0x7e0), uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status, finality)
		VALUES (?, ?, ?, ?, ?, now(), 'canonical', 'provisional')`,
		blockID, f.blockchainID, position, blockHash, fmt.Sprintf("%064x", position-1+0x7e0))
	observation.TxHash, observation.BlockHash, observation.BlockNumber = fmt.Sprintf("%064x", position+0x7a),
		blockHash, uint64(position)
	observation.From, observation.Succeeded = from, true
	if observation.FeeSun == "" {
		observation.FeeSun = "0"
	}
	decoded, err := f.decoder.Decode(observation)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	eventTime := time.Now().UTC().Truncate(time.Microsecond)
	transaction, err := scan.CanonicalTransaction(decoded, &blockID, &eventTime, blockHash)
	if err != nil {
		t.Fatal(err)
	}
	return writeAsScanner(t, f.db, f.blockchainID, transaction)
}

// TRX from treasury, or any sender, to to.
func trxTransfer(to, sun string) chaintron.Observation {
	return chaintron.Observation{ContractType: chaintron.ContractTypeTransfer, To: &to, ValueSun: sun}
}

// A TRC-20 Transfer of atomic token units between two topics, in a call to contract.
func (f tronUnrequested) tokenTransfer(fromTopic, toTopic string, atomic int64) chaintron.Observation {
	contract := f.contract
	return chaintron.Observation{ContractType: chaintron.ContractTypeTriggerSmart, To: &contract, ValueSun: "0",
		Logs: []chaintron.LogObservation{{ContractAddress: f.contract, LogIndex: 0, Data: fmt.Sprintf("0x%064x", atomic),
			Topics: []string{chaintron.TRC20TransferTopic, fromTopic, toTopic}}}}
}

func (f tronUnrequested) drain(t *testing.T, position int64) {
	t.Helper()
	fixture := unrequestedFixture{evmCustomers: evmCustomers{db: f.db, blockchainID: f.blockchainID}}
	fixture.drainStream(t, lateLinkStream, fixture.block(t, position))
}

// "customer asset amount status", in order.
func (f tronUnrequested) incidents(t *testing.T) []string {
	t.Helper()
	var rows []string
	if err := f.db.Raw(`
		SELECT deposit.external_id || ' ' || CASE incident.chain_asset_id WHEN ? THEN 'trx' ELSE 'token' END
		       || ' ' || trim_scale(incident.amount)::text || ' ' || incident.status
		  FROM unrequested_arrival_incidents AS incident
		  JOIN deposit_wallets AS deposit ON deposit.id = incident.deposit_wallet_id
		 ORDER BY 1`, f.native).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}

// The customer's open incident, decided at its amount at the door as the runtime role.
func (f tronUnrequested) resolve(t *testing.T, customer, outcome string) (ops.ResolvedArrival, bool, error) {
	t.Helper()
	var (
		incident uuid.UUID
		amount   string
	)
	if err := f.db.Raw(`SELECT id, trim_scale(amount)::text FROM unrequested_arrival_incidents
	                     WHERE deposit_wallet_id = ? AND status = 'open'`,
		f.customers[customer]).Row().Scan(&incident, &amount); err != nil {
		t.Fatalf("find %s's open incident: %v", customer, err)
	}
	var (
		resolved ops.ResolvedArrival
		decided  bool
		err      error
	)
	review := arrivalReview(t, f.db, incident)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		resolved, decided, err = ops.ResolveArrival(t.Context(), runtime, ops.ResolveArrivalRequest{
			IncidentID: incident, Outcome: outcome, ExpectedAmount: amount, Review: review, Operator: "operator:alice",
			Reason: "TRX for USDT",
		})
	})
	return resolved, decided, err
}

// T1 is paid TRX and T2 the token, each what it did not ask for: each opens an incident, and accepting T1's credits
// it, matched exactly.
func TestATronAddressPaidAnAssetItDidNotRequestOpensAnIncident(t *testing.T) {
	t.Parallel()
	f := seedTronUnrequested(t)
	paidT1 := f.confirm(t, 100, f.stranger, trxTransfer(f.addresses["t1"], "2000000"))
	f.confirm(t, 101, f.stranger, f.tokenTransfer(f.strangerTopic, f.topics["t2"], 7_500_000))
	if got, want := f.incidents(t), []string{"customer-t1 trx 2 open", "customer-t2 token 7.5 open"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("incidents = %q, want %q", got, want)
	}

	if _, decided, err := f.resolve(t, "t1", ops.ArrivalAccept); err != nil || !decided {
		t.Fatalf("accept: decided %t, %v", decided, err)
	}
	f.drain(t, 101)
	var credited string
	if err := f.db.Raw(`SELECT COALESCE(trim_scale(sum(amount)), 0)::text FROM project_asset_postings
	                    WHERE chain_asset_id = ? AND direction = 'credit'`, f.native).Row().Scan(&credited); err != nil {
		t.Fatal(err)
	}
	confirmed := transactionEvents(t, lateLinkFixture{db: f.db, transactionID: paidT1}, "transaction.confirmed")
	if credited != "2" || len(confirmed) != 1 || len(confirmed[0].Wallets) != 1 ||
		confirmed[0].Wallets[0].ExternalID != "customer-t1" {
		t.Fatalf("after the accept, TRX credited %s and transaction.confirmed = %+v; want 2 for customer-t1", credited,
			confirmed)
	}
}

// The listing window on Tron: a TRC-20 payment to T2 is raised once the token is active.
func TestATronTokenPaidDuringItsListingWindowIsRaisedOnceEnabled(t *testing.T) {
	t.Parallel()
	f := seedTronUnrequested(t)
	fixture := unrequestedFixture{evmCustomers: evmCustomers{db: f.db, blockchainID: f.blockchainID}}
	fixture.admit(t, f.token)
	f.confirm(t, 100, f.stranger, f.tokenTransfer(f.strangerTopic, f.topics["t2"], 7_500_000))
	fixture.raise(t)
	if got := f.incidents(t); len(got) != 0 {
		t.Fatalf("a pending token raised %q", got)
	}
	fixture.enable(t, f.token)
	fixture.raise(t)
	if got, want, series := f.incidents(t), []string{"customer-t2 token 7.5 open"}, fixture.series(t); !reflect.DeepEqual(got, want) || series != "1" {
		t.Fatalf("after enable-asset and the pass, incidents = %q (series %q), want %q (series 1)", got, series, want)
	}
}

// The tron-topup attack: accepting a stranger's 2 TRX at a USDT-only address credits 2, and none of our own TRX
// moves there joins the customer's transactions, deposits or balance.
func TestAcceptingAnUnrequestedNativeArrivalLeavesOurOwnTransfersOut(t *testing.T) {
	t.Parallel()
	f := seedTronUnrequested(t)
	t1, treasuryTopic := f.addresses["t1"], f.topics["treasury"]
	paidUSDT := f.confirm(t, 100, f.stranger, f.tokenTransfer(f.strangerTopic, f.topics["t1"], 10_000_000))
	topUp := f.confirm(t, 101, f.treasury, trxTransfer(t1, "1100000"))
	leg := f.tokenTransfer(f.topics["t1"], treasuryTopic, 10_000_000)
	leg.FeeSun = "300000"
	tokenLeg := f.confirm(t, 102, t1, leg)
	leftover := f.confirm(t, 103, t1, trxTransfer(f.treasury, "600000"))
	payout := f.confirm(t, 104, f.treasury, trxTransfer(t1, "500000"))
	if got := f.incidents(t); len(got) != 0 {
		t.Fatalf("our own transfers raised %q", got)
	}
	paid := f.confirm(t, 105, f.stranger, trxTransfer(t1, "2000000"))
	if got, want := f.incidents(t), []string{"customer-t1 trx 2 open"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("incidents = %q, want %q", got, want)
	}

	store, err := repositories.NewSQLExternalAPIStore(f.db, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	deposit := f.customers["t1"]
	listed := func(query repositories.TransactionListQuery) []uuid.UUID {
		t.Helper()
		query.Limit = 50
		records, err := store.ListTransactions(t.Context(), query)
		if err != nil {
			t.Fatalf("listTransactions %+v: %v", query, err)
		}
		var ids []uuid.UUID
		for _, record := range records {
			ids = append(ids, record.ID)
		}
		slices.SortFunc(ids, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
		return ids
	}
	byWallet, asDeposits := listed(repositories.TransactionListQuery{WalletID: &deposit}),
		listed(repositories.TransactionListQuery{Source: "deposit"})

	resolved, decided, err := f.resolve(t, "t1", ops.ArrivalAccept)
	if err != nil || !decided || resolved.Amount != "2" || resolved.Transactions != 1 {
		t.Fatalf("accept = %+v, decided %t, %v; want 2 TRX in one transaction", resolved, decided, err)
	}
	f.drain(t, 105)

	var credited string
	if err := f.db.Raw(`SELECT COALESCE(trim_scale(sum(amount)), 0)::text FROM project_asset_postings
	                    WHERE chain_asset_id = ? AND direction = 'credit'`, f.native).Row().Scan(&credited); err != nil {
		t.Fatal(err)
	}
	if credited != "2" {
		t.Fatalf("TRX credited %s for a 2 TRX arrival", credited)
	}
	confirmed := transactionEvents(t, lateLinkFixture{db: f.db, transactionID: paid}, "transaction.confirmed")
	want := []statusOutboxWallet{{WalletID: deposit.String(), ExternalID: "customer-t1",
		Amounts: []map[string]string{{"asset_id": f.native.String(), "amount": "2"}}}}
	if len(confirmed) != 1 || !reflect.DeepEqual(confirmed[0].Wallets, want) {
		t.Fatalf("transaction.confirmed = %+v, want one naming customer-t1 with 2", confirmed)
	}
	// Only the stranger's payment joins the customer's transactions and the deposits.
	for name, read := range map[string]struct {
		before []uuid.UUID
		query  repositories.TransactionListQuery
	}{
		"?wallet_id=":     {byWallet, repositories.TransactionListQuery{WalletID: &deposit}},
		"?source=deposit": {asDeposits, repositories.TransactionListQuery{Source: "deposit"}},
	} {
		after := listed(read.query)
		added := slices.DeleteFunc(slices.Clone(after), func(id uuid.UUID) bool { return slices.Contains(read.before, id) })
		if !reflect.DeepEqual(added, []uuid.UUID{paid}) {
			t.Errorf("listTransactions %s gained %v, want only the stranger's payment %s", name, added, paid)
		}
		for _, own := range []uuid.UUID{topUp, leftover, payout} {
			if slices.Contains(after, own) {
				t.Errorf("listTransactions %s lists our own transfer %s", name, own)
			}
		}
	}
	if !slices.Contains(byWallet, paidUSDT) || !slices.Contains(byWallet, tokenLeg) {
		t.Fatalf("premise: the customer's USDT deposit and its sweep leg are listed under the wallet, got %v", byWallet)
	}
	// The customer's TRX as the ledger attributes it.
	var balance string
	if err := f.db.Raw(`
		SELECT COALESCE(trim_scale(sum(effect.amount)), 0)::text
		  FROM chain_effects AS effect JOIN chain_events AS event ON event.id = effect.event_id
		 WHERE effect.wallet_id = ? AND effect.chain_asset_id = ? AND event.status = 'canonical'`,
		f.wallets["t1"], f.native).Row().Scan(&balance); err != nil {
		t.Fatal(err)
	}
	if balance != "2" {
		t.Fatalf("the customer's TRX balance is %s, want 2", balance)
	}
}

// The dismiss-reorg attack on Tron: once a reorg takes the dismissed 10 USDT at T2, a new 3 opens an incident for 3.
func TestATronDismissalStopsCountingOnceAReorgTakesWhatItCovered(t *testing.T) {
	t.Parallel()
	f := seedTronUnrequested(t)
	fixture := unrequestedFixture{evmCustomers: evmCustomers{db: f.db, blockchainID: f.blockchainID}}
	dismissed := f.confirm(t, 100, f.stranger, f.tokenTransfer(f.strangerTopic, f.topics["t2"], 10_000_000))
	if resolved, decided, err := f.resolve(t, "t2", ops.ArrivalDismiss); err != nil || !decided || resolved.Amount != "10" {
		t.Fatalf("dismiss = %+v, decided %t, %v", resolved, decided, err)
	}
	revertThroughTheScanner(t, lateLinkFixture{db: f.db, transactionID: dismissed})
	mustExec(t, f.db, `UPDATE chain_blocks SET status = 'orphaned' WHERE blockchain_id = ? AND position = 100`, f.blockchainID)
	f.confirm(t, 101, f.stranger, f.tokenTransfer(f.strangerTopic, f.topics["t2"], 3_000_000))
	if got, want, series := f.incidents(t), []string{"customer-t2 token 10 dismissed", "customer-t2 token 3 open"},
		fixture.series(t); !reflect.DeepEqual(got, want) || series != "1" {
		t.Fatalf("after a new 3, incidents = %q (series %q), want %q (series 1)", got, series, want)
	}
}
