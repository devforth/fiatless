package confirmationworker

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/depositrecon"
	"fiatless/internal/ops"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Customer D asked for the token only, as a USDT invoice does.
func seedTokenOnlyCustomer(t *testing.T, f evmCustomers) (string, uuid.UUID) {
	t.Helper()
	address := common.HexToAddress("0x" + strings.Repeat("d4", 20)).Hex()
	walletID, depositID := uuid.New(), uuid.MustParse("00000000-0000-4000-8000-00000000000d")
	mustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		SELECT ?, ?, id, 4, 'm/44''/60''/0''/0/4', now(), now() FROM wallet_meta WHERE blockchain_id = ?`,
		walletID, address, f.blockchainID)
	mustExec(t, f.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type,
			address, status, next_attempt_at, completed_at, requested_by
		) VALUES (?, ?, ?, 'customer-d4', 'evm_hex', 'evm_hex', ?, 'active', NULL, now(), 'unrequested-arrival-test')`,
		depositID, f.blockchainID, walletID, address)
	mustExec(t, f.db, `
		INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision)
		VALUES (?, ?, ?, 1)`, depositID, f.blockchainID, f.token)
	return address, depositID
}

// C asked for ether only and D for the token only; a second token, as USDC beside USDT, is active too.
type unrequestedFixture struct {
	evmCustomers
	customerC, customerD string
	depositC, depositD   uuid.UUID
	second               uuid.UUID
	secondContract       string
}

func seedUnrequested(t *testing.T) unrequestedFixture {
	t.Helper()
	return seedUnrequestedOn(t, "11155111")
}

func seedUnrequestedOn(t *testing.T, reference string) unrequestedFixture {
	t.Helper()
	f := unrequestedFixture{evmCustomers: seedEVMCustomersOn(t, reference), secondContract: "0x" + strings.Repeat("3c", 20)}
	f.customerC, f.depositC = seedEtherOnlyCustomer(t, f.evmCustomers)
	f.customerD, f.depositD = seedTokenOnlyCustomer(t, f.evmCustomers)
	// Both histories walked: an accept waits for that.
	mustExec(t, f.db, `UPDATE deposit_wallets SET history_sync_status = 'completed', history_sync_completed_at = now()
	                    WHERE id IN (?, ?)`, f.depositC, f.depositD)
	f.second = uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_assets (
			id, blockchain_id, coin_id, asset_key, standard, amount_model, decimals, identity, registered_revision
		) SELECT ?, blockchain_id, coin_id, ?, 'evm_erc20', 'atomic_integer', 6,
		         jsonb_build_object('contract_address', ?::text), 1
		    FROM chain_assets WHERE id = ?`, f.second, "evm:erc20:"+f.secondContract, f.secondContract, f.token)
	mustExec(t, f.db, `
		INSERT INTO chain_asset_states (
			chain_asset_id, blockchain_id, state, deposit_enabled, withdraw_enabled, allowlist_revision,
			verified_position, verification
		) VALUES (?, ?, 'active', true, true, 1, 0, '{"source": "test"}')`, f.second, f.blockchainID)
	// Revision 1 lists it, as one listed beside the first token would.
	testutil.WithTriggersDisabled(t, f.db, "asset_allowlist_revisions", func(tx *gorm.DB) {
		mustExec(t, tx, `
			UPDATE asset_allowlist_revisions
			   SET manifest = manifest || jsonb_build_array(jsonb_build_object('asset_id', ?::text)),
			       asset_count = asset_count + 1
			 WHERE blockchain_id = ? AND revision = 1`, f.second, f.blockchainID)
	})
	return f
}

// A call from from in a new canonical block at position, decoded by the real decoder.
func (f unrequestedFixture) payAt(
	t *testing.T, position int64, from string, logs []chainevm.LogObservation, internal []chainevm.InternalTransfer,
) canonical.Transaction {
	t.Helper()
	return f.observe(t, position, chainevm.Observation{From: from, To: new(f.caller), ValueAtomic: "0", Logs: logs,
		InternalTransfers: internal})
}

// A plain transfer of wei from from to to, in a new canonical block at position.
func (f unrequestedFixture) transferAt(t *testing.T, position int64, from, to, wei string) canonical.Transaction {
	t.Helper()
	return f.observe(t, position, chainevm.Observation{From: from, To: new(strings.ToLower(to)), ValueAtomic: wei})
}

func (f unrequestedFixture) observe(t *testing.T, position int64, observation chainevm.Observation) canonical.Transaction {
	t.Helper()
	blockHash := fmt.Sprintf("0x%064x", position+0xa11)
	blockID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status, finality)
		VALUES (?, ?, ?, ?, ?, now(), 'canonical', 'provisional')`,
		blockID, f.blockchainID, position, blockHash, fmt.Sprintf("0x%064x", position-1+0xa11))
	decoder, err := chainevm.NewDecoder(chainevm.Asset{ChainAssetID: f.native, Decimals: 18},
		map[string]chainevm.Asset{f.contract: {ChainAssetID: f.token, Decimals: 6},
			f.secondContract: {ChainAssetID: f.second, Decimals: 6}})
	if err != nil {
		t.Fatal(err)
	}
	observation.TxHash, observation.BlockHash, observation.BlockNumber = fmt.Sprintf("0x%064x", position+0x7a),
		blockHash, uint64(position)
	observation.FeeAtomic, observation.Input, observation.Succeeded = "21000000000000", "0x", true
	decoded, err := decoder.Decode(observation)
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

// Ether traced to address.
func etherTo(address, wei string) []chainevm.InternalTransfer {
	return []chainevm.InternalTransfer{{TracePath: "0", From: "0x" + strings.Repeat("c0", 20),
		To: strings.ToLower(address), ValueAtomic: wei}}
}

// Writes the transaction as the scanner, moves the live checkpoint past its block and drains the confirmation
// worker, all as the runtime role.
func (f unrequestedFixture) confirmPayment(t *testing.T, transaction canonical.Transaction) uuid.UUID {
	t.Helper()
	transactionID := writeAsScanner(t, f.db, f.blockchainID, transaction, f.addressMode())
	f.drain(t, transaction.Block)
	return transactionID
}

func (f unrequestedFixture) drain(t *testing.T, block canonical.BlockReference) {
	t.Helper()
	f.drainStream(t, chainevm.Stream, block)
}

func (f unrequestedFixture) drainStream(t *testing.T, stream string, block canonical.BlockReference) {
	t.Helper()
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		mustExec(t, runtime, `
			INSERT INTO chain_sync_checkpoints (
				id, blockchain_id, stream, next_position, last_block_id, last_block_hash, allowlist_revision,
				version, observed_position, observed_hash, node_heads_observed_at, last_successful_scan_at,
				scanner_stale, scanner_lag
			) VALUES (?, ?, ?, ?, ?, ?, 1, 1, ?, ?, now(), now(), false, 0)
			ON CONFLICT (blockchain_id, stream) DO UPDATE
			   SET next_position = EXCLUDED.next_position, last_block_id = EXCLUDED.last_block_id,
			       last_block_hash = EXCLUDED.last_block_hash, observed_position = EXCLUDED.observed_position,
			       observed_hash = EXCLUDED.observed_hash, version = chain_sync_checkpoints.version + 1`,
			uuid.New(), f.blockchainID, stream, block.Position+1, block.ID, block.Hash, block.Position, block.Hash)
		processor, err := NewProcessor(runtime, "unrequested-arrival-test")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Drain(t.Context(), processor, f.blockchainID, stream, 50); err != nil {
			t.Fatalf("drain the confirmation worker: %v", err)
		}
	})
}

// Every incident on the network, in order: "customer asset amount status".
func (f unrequestedFixture) arrivals(t *testing.T) []string {
	t.Helper()
	var rows []string
	if err := f.db.Raw(`
		SELECT deposit.external_id || ' ' || CASE incident.chain_asset_id WHEN ? THEN 'native' WHEN ? THEN 'token'
		       ELSE 'second' END
		       || ' ' || trim_scale(incident.amount)::text || ' ' || incident.status
		  FROM unrequested_arrival_incidents AS incident
		  JOIN deposit_wallets AS deposit ON deposit.id = incident.deposit_wallet_id
		 WHERE incident.blockchain_id = ?
		 ORDER BY 1`, f.native, f.token, f.blockchainID).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}

// The pass the deposit reconciliation task runs first every cycle, as the runtime role.
func (f unrequestedFixture) raise(t *testing.T) {
	t.Helper()
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := depositrecon.RaiseArrivals(t.Context(), runtime, f.blockchainID); err != nil {
			t.Fatalf("raise the unrequested arrivals: %v", err)
		}
	})
}

// fiatless_unrequested_arrivals_open for the network as /metrics renders it, "" when the series is absent.
func (f unrequestedFixture) series(t *testing.T) string {
	t.Helper()
	return unrequestedSeries(t, f.db, f.blockchainID)
}

// The collector's own query, read from server/metrics.go and run as the runtime role.
func unrequestedSeries(t *testing.T, db *gorm.DB, network uuid.UUID) string {
	t.Helper()
	source, err := os.ReadFile(filepath.Join("..", "server", "metrics.go"))
	if err != nil {
		t.Fatalf("read the metrics collector: %v", err)
	}
	match := regexp.MustCompile("(?s)metric: +\"fiatless_unrequested_arrivals_open\",.*?sql: +`(.*?)`").FindSubmatch(source)
	if match == nil {
		t.Fatal("server/metrics.go no longer declares fiatless_unrequested_arrivals_open with one SQL literal")
	}
	var rows []struct {
		Label string  `gorm:"column:label"`
		Value float64 `gorm:"column:value"`
	}
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := runtime.Raw(`SELECT series.* FROM (` + string(match[1]) + `) AS series(label, value)`).
			Scan(&rows).Error; err != nil {
			t.Fatalf("read fiatless_unrequested_arrivals_open: %v", err)
		}
	})
	for _, row := range rows {
		if row.Label == network.String() {
			return strconv.FormatFloat(row.Value, 'f', -1, 64)
		}
	}
	return ""
}

// As admit-asset leaves a token: decoded, with every capability off until enable-asset.
func (f unrequestedFixture) admit(t *testing.T, asset uuid.UUID) {
	t.Helper()
	mustExec(t, f.db, `
		UPDATE chain_asset_states
		   SET state = 'pending_validation', reason_code = 'admitted_pending_validation', deposit_enabled = false,
		       withdraw_enabled = false, sweep_enabled = false, verified_position = NULL, verified_block_hash = NULL
		 WHERE chain_asset_id = ?`, asset)
}

// enable-asset as the CLI runs it.
func (f unrequestedFixture) enable(t *testing.T, asset uuid.UUID) {
	t.Helper()
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if _, err := ops.EnableAsset(t.Context(), runtime, ops.EnableAssetRequest{
			ChainAssetID: asset, BlockchainID: f.blockchainID, Deposit: true, Withdraw: true,
			Operator: "operator:alice", Reason: "listing", VerificationSource: "explorer",
		}); err != nil {
			t.Fatalf("enable-asset: %v", err)
		}
	})
}

func (f unrequestedFixture) scalar(t *testing.T, query string, args ...any) string {
	t.Helper()
	var value string
	if err := f.db.Raw(query, args...).Row().Scan(&value); err != nil {
		t.Fatal(err)
	}
	return value
}

// The finder's probe and the refuter's, ported: in one stranger's call C (ether only) is paid the token, and D (the
// token only) ether and the second token. Nothing posts or tells the merchant; each address and asset opens one incident.
func TestAnUnrequestedArrivalOpensAnIncidentAndCreditsNothing(t *testing.T) {
	t.Parallel()
	f := seedUnrequested(t)
	paid := f.confirmPayment(t, f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(4, f.contract, f.stranger, f.customerC, 250_000_000),
		erc20TransferLog(5, f.secondContract, f.stranger, f.customerD, 30_000_000),
	}, etherTo(f.customerD, "1000000000000000000")))

	if state, postings, told := f.scalar(t, `SELECT state FROM chain_transactions WHERE id = ?`, paid),
		f.scalar(t, `SELECT count(*)::text FROM project_asset_postings`),
		f.scalar(t, `SELECT count(*)::text FROM outbox_events WHERE aggregate_id = ?`, paid.String()); state != "confirmed" ||
		postings != "0" || told != "0" {
		t.Fatalf("premise: a confirmed payment nobody credits (state %s, postings %s, events %s)", state, postings, told)
	}
	if got, want := f.arrivals(t), []string{
		"customer-c3 token 250 open", "customer-d4 native 1 open", "customer-d4 second 30 open",
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("incidents = %q, want %q", got, want)
	}

	// More of the same follows the open incident; the other address is left as it was.
	f.confirmPayment(t, f.payAt(t, 101, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(2, f.contract, f.stranger, f.customerC, 4_500_000)}, nil))
	if got, want := f.arrivals(t), []string{
		"customer-c3 token 254.5 open", "customer-d4 native 1 open", "customer-d4 second 30 open",
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("after a second payment, incidents = %q, want %q", got, want)
	}
}

// Our own top-up to a token-only address, a zero-value transfer and a token not yet active are not arrivals; a
// stranger's ether is.
func TestOnlyAStrangersPaymentOfAnActiveAssetOpensAnIncident(t *testing.T) {
	t.Parallel()
	f := seedUnrequested(t)
	mustExec(t, f.db, `
		UPDATE chain_asset_states
		   SET state = 'pending_validation', reason_code = 'awaiting_verification', deposit_enabled = false,
		       withdraw_enabled = false, sweep_enabled = false
		 WHERE chain_asset_id = ?`, f.second)
	f.confirmPayment(t, f.transferAt(t, 100, f.treasury, f.customerD, "300000000000000"))
	f.confirmPayment(t, f.payAt(t, 101, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(4, f.contract, f.stranger, f.customerC, 0),
		erc20TransferLog(5, f.secondContract, f.stranger, f.customerC, 6_000_000)}, nil))
	if got := f.arrivals(t); len(got) != 0 {
		t.Fatalf("our top-up, a zero transfer or an inactive token opened %q", got)
	}
	if atC := f.scalar(t, `SELECT COALESCE(trim_scale(sum(amount)), 0)::text FROM chain_effects
	                        WHERE chain_asset_id = ? AND address = lower(?)`, f.second, f.customerC); atC != "6" {
		t.Fatalf("premise: the inactive token is recorded at C, found %s", atC)
	}
	// The top-up is recorded at D, so only the sender kept it out.
	if atD := f.scalar(t, `SELECT COALESCE(trim_scale(sum(amount)), 0)::text FROM chain_effects
	                        WHERE chain_asset_id = ? AND address = lower(?)`, f.native, f.customerD); atD != "0.0003" {
		t.Fatalf("premise: the top-up is at D, found %s", atD)
	}
	f.confirmPayment(t, f.transferAt(t, 102, f.stranger, f.customerD, "20000000000000000"))
	if got, want := f.arrivals(t), []string{"customer-d4 native 0.02 open"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("incidents = %q, want only the stranger's ether %q", got, want)
	}
}

// A reorg that takes one arrival lowers the incident; one that takes the last closes it.
func TestAReorgLowersOrClosesTheIncident(t *testing.T) {
	t.Parallel()
	f := seedUnrequested(t)
	first := f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(4, f.contract, f.stranger, f.customerC, 7_000_000)}, nil)
	firstID := f.confirmPayment(t, first)
	second := f.payAt(t, 101, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(4, f.contract, f.stranger, f.customerC, 3_000_000)}, nil)
	secondID := f.confirmPayment(t, second)
	if got, want := f.arrivals(t), []string{"customer-c3 token 10 open"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("incidents = %q, want %q", got, want)
	}

	f.reorg(t, secondID, second.Block.Hash)
	if got, want := f.arrivals(t), []string{"customer-c3 token 7 open"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("after the second payment's reorg, incidents = %q, want %q", got, want)
	}
	f.reorg(t, firstID, first.Block.Hash)
	if got, want := f.arrivals(t), []string{"customer-c3 token 7 resolved"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("after both reorgs, incidents = %q, want %q", got, want)
	}
}
