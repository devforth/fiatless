package confirmationworker

import (
	"bytes"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/chainsync/scan"
	chaintron "fiatless/internal/chainsync/tron"
	"fiatless/internal/models"
	"fiatless/internal/ops"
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

// On Tron, addresses are case significant: T1 asked for the token only (a USDT invoice) and is paid TRX; T2 asked for
// TRX only and is paid the token. Each opens an incident, and accepting T1's credits it, matched exactly.
func TestATronAddressPaidAnAssetItDidNotRequestOpensAnIncident(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID, chainID, coinID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	native := provisioning.DeriveCanonicalAssetID(blockchainID, "native")
	contract, _ := tronAddress(t, 0x7c)
	token := provisioning.DeriveCanonicalAssetID(blockchainID, "tron:trc20:"+contract)
	treasury, _ := tronAddress(t, 0x70)
	stranger, strangerTopic := tronAddress(t, 0x5e)
	mustExec(t, db, `INSERT INTO coins (id, code, name, symbol, is_active) VALUES (?, ?, 'Tronix', 'TRX', true)`,
		coinID, "trx-"+suffix)
	mustExec(t, db, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
	                 VALUES (?, ?, 'Tron', 'TRX', ?, true)`, chainID, "tron-"+suffix, coinID)
	mustExec(t, db, `INSERT INTO blockchains (id, chain_id, name, symbol, network) VALUES (?, ?, 'Tron', 'TRX', ?)`,
		blockchainID, chainID, string(models.TronTestnetNile))
	mustExec(t, db, `
		INSERT INTO asset_allowlist_revisions (
			blockchain_id, revision, manifest, asset_count, content_hash, created_by, activated_at
		) VALUES (?, 1, jsonb_build_array(jsonb_build_object('asset_id', ?::text),
		          jsonb_build_object('asset_id', ?::text)), 2, ?, 'unrequested-tron-test', now())`,
		blockchainID, native, token, "sha256:unrequested-tron-"+suffix)
	if err := provisioning.Seed(t.Context(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "tron", Reference: "0xcd8690dc", NativeDecimals: 6,
		RequiredConfirmations: 1, ProvisioningReason: "unrequested tron test", VerificationSource: "test",
	}}, "unrequested-tron-test"); err != nil {
		t.Fatalf("provision the network: %v", err)
	}
	mustExec(t, db, `
		INSERT INTO chain_assets (
			id, blockchain_id, coin_id, asset_key, standard, amount_model, decimals, identity, registered_revision
		) VALUES (?, ?, ?, ?, 'tron_trc20', 'atomic_integer', 6, jsonb_build_object('contract_address', ?::text), 1)`,
		token, blockchainID, coinID, "tron:trc20:"+contract, contract)
	mustExec(t, db, `
		INSERT INTO chain_asset_states (
			chain_asset_id, blockchain_id, state, deposit_enabled, withdraw_enabled, allowlist_revision,
			verified_position, verification
		) VALUES (?, ?, 'active', true, true, 1, 0, '{"source": "test"}')`, token, blockchainID)
	metaID := uuid.New()
	mustExec(t, db, `INSERT INTO wallet_meta (id, main_wallet, blockchain_id) VALUES (?, ?, ?)`, metaID, treasury,
		blockchainID)
	customers := map[string]uuid.UUID{}
	addresses := map[string]string{}
	for index, customer := range []struct {
		name      string
		fill      byte
		requested uuid.UUID
	}{{"treasury", 0x70, uuid.Nil}, {"t1", 0x71, token}, {"t2", 0x72, native}} {
		address, _ := tronAddress(t, customer.fill)
		walletID := uuid.New()
		mustExec(t, db, `
			INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, now(), now())`, walletID, address, metaID, index,
			fmt.Sprintf("m/44'/195'/0'/0/%d", index))
		if customer.requested == uuid.Nil {
			continue
		}
		depositID := uuid.New()
		mustExec(t, db, `
			INSERT INTO deposit_wallets (
				id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type, address,
				status, next_attempt_at, completed_at, requested_by
			) VALUES (?, ?, ?, ?, 'tron_base58check', 'tron_base58check', ?, 'active', NULL, now(), 'tron-test')`,
			depositID, blockchainID, walletID, "customer-"+customer.name, address)
		mustExec(t, db, `
			INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision)
			VALUES (?, ?, ?, 1)`, depositID, blockchainID, customer.requested)
		customers[customer.name], addresses[customer.name] = depositID, address
	}
	_, t2Topic := tronAddress(t, 0x72)

	decoder, err := chaintron.NewDecoder(chaintron.Asset{ChainAssetID: native, Decimals: 6},
		map[string]chaintron.Asset{contract: {ChainAssetID: token, Decimals: 6}})
	if err != nil {
		t.Fatal(err)
	}
	confirm := func(position int64, observation chaintron.Observation) uuid.UUID {
		t.Helper()
		blockHash, blockID := fmt.Sprintf("%064x", position+0x7e0), uuid.New()
		mustExec(t, db, `
			INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status, finality)
			VALUES (?, ?, ?, ?, ?, now(), 'canonical', 'provisional')`,
			blockID, blockchainID, position, blockHash, fmt.Sprintf("%064x", position-1+0x7e0))
		observation.TxHash, observation.BlockHash, observation.BlockNumber = fmt.Sprintf("%064x", position+0x7a),
			blockHash, uint64(position)
		observation.From, observation.FeeSun, observation.Succeeded = stranger, "0", true
		decoded, err := decoder.Decode(observation)
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		eventTime := time.Now().UTC().Truncate(time.Microsecond)
		transaction, err := scan.CanonicalTransaction(decoded, &blockID, &eventTime, blockHash)
		if err != nil {
			t.Fatal(err)
		}
		transactionID := writeAsScanner(t, db, blockchainID, transaction)
		f := unrequestedFixture{evmCustomers: evmCustomers{db: db, blockchainID: blockchainID}}
		f.drainStream(t, lateLinkStream, transaction.Block)
		return transactionID
	}
	t1 := addresses["t1"]
	paidT1 := confirm(100, chaintron.Observation{ContractType: chaintron.ContractTypeTransfer, To: &t1,
		ValueSun: "2000000"})
	confirm(101, chaintron.Observation{ContractType: chaintron.ContractTypeTriggerSmart, To: &contract, ValueSun: "0",
		Logs: []chaintron.LogObservation{{ContractAddress: contract, LogIndex: 0,
			Data:   fmt.Sprintf("0x%064x", 7_500_000),
			Topics: []string{chaintron.TRC20TransferTopic, strangerTopic, t2Topic}}}})

	incidents := func() []string {
		var rows []string
		if err := db.Raw(`
			SELECT deposit.external_id || ' ' || CASE incident.chain_asset_id WHEN ? THEN 'trx' ELSE 'token' END
			       || ' ' || trim_scale(incident.amount)::text || ' ' || incident.status
			  FROM unrequested_arrival_incidents AS incident
			  JOIN deposit_wallets AS deposit ON deposit.id = incident.deposit_wallet_id
			 ORDER BY 1`, native).Scan(&rows).Error; err != nil {
			t.Fatal(err)
		}
		return rows
	}
	if got, want := incidents(), []string{"customer-t1 trx 2 open", "customer-t2 token 7.5 open"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("incidents = %q, want %q", got, want)
	}

	var incident uuid.UUID
	if err := db.Raw(`SELECT id FROM unrequested_arrival_incidents WHERE deposit_wallet_id = ?`, customers["t1"]).
		Row().Scan(&incident); err != nil {
		t.Fatal(err)
	}
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if _, decided, err := ops.ResolveArrival(t.Context(), runtime, ops.ResolveArrivalRequest{
			IncidentID: incident, Outcome: ops.ArrivalAccept, Operator: "operator:alice", Reason: "TRX for USDT",
		}); err != nil || !decided {
			t.Fatalf("accept: decided %t, %v", decided, err)
		}
	})
	f := unrequestedFixture{evmCustomers: evmCustomers{db: db, blockchainID: blockchainID}}
	f.drainStream(t, lateLinkStream, f.block(t, 101))
	var credited string
	if err := db.Raw(`SELECT COALESCE(trim_scale(sum(amount)), 0)::text FROM project_asset_postings
	                  WHERE chain_asset_id = ? AND direction = 'credit'`, native).Row().Scan(&credited); err != nil {
		t.Fatal(err)
	}
	confirmed := transactionEvents(t, lateLinkFixture{db: db, transactionID: paidT1}, "transaction.confirmed")
	if credited != "2" || len(confirmed) != 1 || len(confirmed[0].Wallets) != 1 ||
		confirmed[0].Wallets[0].ExternalID != "customer-t1" {
		t.Fatalf("after the accept, TRX credited %s and transaction.confirmed = %+v; want 2 for customer-t1", credited,
			confirmed)
	}
}
