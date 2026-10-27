package server

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/confirmationworker"
	"fiatless/internal/models"
	"fiatless/internal/ops"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The refuter's probe, ported: C asked for ether only and is paid 250 of an active token; D asked for the token only
// (a USDT invoice) and is paid 1 ether. Real decoder, writer and worker as fiatless_runtime, then /metrics as the
// runtime role: one open incident per address and asset feeds UnrequestedArrivalsOpen. Accepting C's makes it an
// ordinary deposit: its incident closes and DepositsNotSwept now watches it for a sweep.
func TestAnUnrequestedArrivalReachesTheMetricsAndAnAcceptedOneTheSweepAlert(t *testing.T) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	defer cleanup()
	db := testutil.NewPostgresDB(t)
	address := func(fill string) string { return common.HexToAddress("0x" + strings.Repeat(fill, 20)).Hex() }
	blockchainID, chainID, coinID := uuid.New(), uuid.New(), uuid.New()
	contract := "0x1212121212121212121212121212121212121212"
	treasury, customerC, customerD := address("70"), address("c3"), address("d4")
	stranger, caller := "0x"+strings.Repeat("5e", 20), "0x"+strings.Repeat("c0", 20)
	native := provisioning.DeriveCanonicalAssetID(blockchainID, "native")
	token := provisioning.DeriveCanonicalAssetID(blockchainID, "evm:erc20:"+contract)
	suffix := blockchainID.String()[:8]
	mustSeed(t, db, `INSERT INTO coins (id, code, name, symbol, is_active) VALUES (?, ?, 'Ether', 'ETH', true)`,
		coinID, "eth-"+suffix)
	mustSeed(t, db, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
	                 VALUES (?, ?, 'Ethereum', 'ETH', ?, true)`, chainID, "eth-"+suffix, coinID)
	mustSeed(t, db, `INSERT INTO blockchains (id, chain_id, name, symbol, network)
	                 VALUES (?, ?, 'Unrequested arrival metrics', 'ETH', 'testnet')`, blockchainID, chainID)
	mustSeed(t, db, `
		INSERT INTO asset_allowlist_revisions (
			blockchain_id, revision, manifest, asset_count, content_hash, created_by, activated_at
		) VALUES (?, 1, jsonb_build_array(jsonb_build_object('asset_id', ?::text),
		          jsonb_build_object('asset_id', ?::text)), 2, ?, 'metrics-test', now())`,
		blockchainID, native, token, "sha256:unrequested-"+suffix)
	if err := provisioning.Seed(t.Context(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "eip155", Reference: "97", NativeDecimals: 18,
		RequiredConfirmations: 1, ProvisioningReason: "unrequested metrics", VerificationSource: "test",
	}}, "metrics-test"); err != nil {
		t.Fatalf("provision: %v", err)
	}
	mustSeed(t, db, `
		INSERT INTO chain_assets (
			id, blockchain_id, coin_id, asset_key, standard, amount_model, decimals, identity, registered_revision
		) VALUES (?, ?, ?, ?, 'evm_erc20', 'atomic_integer', 6, jsonb_build_object('contract_address', ?::text), 1)`,
		token, blockchainID, coinID, "evm:erc20:"+contract, contract)
	mustSeed(t, db, `
		INSERT INTO chain_asset_states (
			chain_asset_id, blockchain_id, state, deposit_enabled, withdraw_enabled, allowlist_revision,
			verified_position, verification
		) VALUES (?, ?, 'active', true, true, 1, 0, '{"source": "test"}')`, token, blockchainID)
	metaID := uuid.New()
	mustSeed(t, db, `INSERT INTO wallet_meta (id, main_wallet, blockchain_id) VALUES (?, ?, ?)`, metaID, treasury,
		blockchainID)
	depositC, depositD := uuid.New(), uuid.New()
	for index, wallet := range []struct {
		id        uuid.UUID
		address   string
		requested uuid.UUID
	}{{uuid.New(), treasury, uuid.Nil}, {depositC, customerC, native}, {depositD, customerD, token}} {
		mustSeed(t, db, `
			INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, now(), now())`,
			wallet.id, wallet.address, metaID, index, fmt.Sprintf("m/44'/60'/0'/0/%d", index))
		if wallet.requested == uuid.Nil {
			continue
		}
		mustSeed(t, db, `
			INSERT INTO deposit_wallets (
				id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type, address,
				status, next_attempt_at, completed_at, requested_by, history_sync_status, history_sync_completed_at
			) VALUES (?, ?, ?, ?, 'evm_hex', 'evm_hex', ?, 'active', NULL, now(), 'metrics-test', 'completed', now())`,
			wallet.id, blockchainID, wallet.id, "customer-"+strings.ToLower(wallet.address[2:4]), wallet.address)
		mustSeed(t, db, `
			INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision)
			VALUES (?, ?, ?, 1)`, wallet.id, blockchainID, wallet.requested)
	}
	// Both assets are swept, so DepositsNotSwept would see a credited deposit of either.
	for _, asset := range []uuid.UUID{native, token} {
		mustSeed(t, db, `UPDATE chain_asset_states SET sweep_enabled = true WHERE chain_asset_id = ?`, asset)
		mustSeed(t, db, `
			INSERT INTO chain_sweep_policies (chain_asset_id, blockchain_id, minimum_sweep_amount, created_by, change_reason)
			VALUES (?, ?, 1, 'metrics-test', 'pilot assets are swept')`, asset, blockchainID)
	}

	// Block 100: a stranger's call pays C 250 of the token (a Transfer log) and D 1 ether (a traced internal call).
	const position = 100
	blockHash := "0x" + strings.Repeat("b8", 32)
	blockID := uuid.New()
	mustSeed(t, db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status, finality)
		VALUES (?, ?, ?, ?, ?, now(), 'canonical', 'provisional')`,
		blockID, blockchainID, position, blockHash, "0x"+strings.Repeat("cd", 32))
	decoder, err := chainevm.NewDecoder(chainevm.Asset{ChainAssetID: native, Decimals: 18},
		map[string]chainevm.Asset{contract: {ChainAssetID: token, Decimals: 6}})
	if err != nil {
		t.Fatal(err)
	}
	topic := func(a string) string { return "0x" + strings.Repeat("0", 24) + strings.ToLower(a[2:]) }
	decoded, err := decoder.Decode(chainevm.Observation{
		TxHash: "0x" + strings.Repeat("e8", 32), BlockHash: blockHash, BlockNumber: position,
		From: stranger, To: &caller, ValueAtomic: "0", FeeAtomic: "21000000000000", Input: "0x", Succeeded: true,
		Logs: []chainevm.LogObservation{{ContractAddress: contract, LogIndex: 4,
			Topics: []string{chainevm.ERC20TransferTopic, topic(stranger), topic(customerC)},
			Data:   fmt.Sprintf("0x%064x", big.NewInt(250_000_000))}},
		InternalTransfers: []chainevm.InternalTransfer{{TracePath: "0", From: caller,
			To: strings.ToLower(customerD), ValueAtomic: "1000000000000000000"}},
	})
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	eventTime := time.Now().UTC().Truncate(time.Microsecond)
	transaction, err := scan.CanonicalTransaction(decoded, &blockID, &eventTime, blockHash)
	if err != nil {
		t.Fatal(err)
	}
	drain := func(runtime *gorm.DB) {
		t.Helper()
		processor, err := confirmationworker.NewProcessor(runtime, "unrequested-metrics")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := confirmationworker.Drain(t.Context(), processor, blockchainID, chainevm.Stream, 10); err != nil {
			t.Fatalf("drain: %v", err)
		}
	}
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		writer, err := canonical.NewWriter(runtime, canonical.WithAddressMode(blockchainID, canonical.AddressCaseInsensitive))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write(t.Context(), canonical.Batch{
			BlockchainID: blockchainID, AllowlistRevision: 1, Source: models.ChainEventSourceNode,
			Provider: "metrics:test", Status: models.ChainEventStatusCanonical,
			Finality: models.ChainFinalityProvisional, ObservedAt: time.Now().UTC().Truncate(time.Microsecond),
			ObservationMeta: []byte(`{"rpc":"metrics"}`), Transactions: []canonical.Transaction{transaction},
		}); err != nil {
			t.Fatalf("write: %v", err)
		}
		mustSeed(t, runtime, `
			INSERT INTO chain_sync_checkpoints (
				id, blockchain_id, stream, next_position, last_block_id, last_block_hash, allowlist_revision,
				version, observed_position, observed_hash, node_heads_observed_at, last_successful_scan_at,
				scanner_stale, scanner_lag
			) VALUES (?, ?, ?, ?, ?, ?, 1, 1, ?, ?, now(), now(), false, 0)`,
			uuid.New(), blockchainID, chainevm.Stream, position+1, blockID, blockHash, position, blockHash)
		drain(runtime)
	})

	render := func() string {
		t.Helper()
		var rendered string
		testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			rendered, err = newMetricsCollector(runtime, nil, nil).render(context.Background())
			if err != nil {
				t.Fatalf("render metrics: %v", err)
			}
		})
		return rendered
	}
	open := fmt.Sprintf(`fiatless_unrequested_arrivals_open{network_id="%s"} `, blockchainID)
	unswept := fmt.Sprintf(`fiatless_deposit_unswept_seconds{asset_id="%s",network_id="%s"}`, token, blockchainID)
	if rendered := render(); !strings.Contains(rendered, open+"2\n") || strings.Contains(rendered, unswept) {
		t.Fatalf("want two open incidents and no unswept token deposit before the accept:\n%s", rendered)
	}

	var (
		incident       uuid.UUID
		amount, review string
	)
	if err := db.Raw(`SELECT id, trim_scale(amount)::text, unrequested_arrival_review(deposit_wallet_id, chain_asset_id)
	                    FROM unrequested_arrival_incidents
	                   WHERE deposit_wallet_id = ? AND status = 'open'`, depositC).Row().Scan(&incident, &amount, &review); err != nil {
		t.Fatal(err)
	}
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if _, _, err := ops.ResolveArrival(t.Context(), runtime, ops.ResolveArrivalRequest{
			IncidentID: incident, Outcome: ops.ArrivalAccept, ExpectedAmount: amount, Review: review,
			Operator: "operator:alice", Reason: "token for ether",
		}); err != nil {
			t.Fatalf("accept: %v", err)
		}
		drain(runtime)
	})
	if rendered := render(); !strings.Contains(rendered, open+"1\n") || !strings.Contains(rendered, unswept) {
		t.Fatalf("want one open incident and the accepted token deposit waiting for a sweep:\n%s", rendered)
	}
}
