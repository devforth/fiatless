package confirmationworker

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	tronaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/address"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// The EVM customers with a second token, as USDC beside USDT.
type evmArrivals struct {
	evmCustomers
	second         uuid.UUID
	secondContract string
}

func seedEVMArrivalsOn(t *testing.T, reference string) evmArrivals {
	t.Helper()
	f := evmArrivals{evmCustomers: seedEVMCustomersOn(t, reference), secondContract: "0x" + strings.Repeat("3c", 20)}
	f.second = uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_assets (
			id, blockchain_id, coin_id, asset_key, standard, amount_model, decimals, identity, registered_revision,
			state, deposit_enabled, withdraw_enabled, verified_position
		) SELECT ?, blockchain_id, coin_id, ?, 'evm_erc20', 'atomic_integer', 6,
		         jsonb_build_object('contract_address', ?::text), 1, 'active', true, true, 0
		    FROM chain_assets WHERE id = ?`, f.second, "evm:erc20:"+f.secondContract, f.secondContract, f.token)
	// Revision 1 lists it, as one listed beside the first token would.
	testutil.WithTriggersDisabled(t, f.db, "asset_allowlist_revisions", func(tx *gorm.DB) {
		mustExec(t, tx, `
			UPDATE asset_allowlist_revisions
			   SET manifest = manifest || jsonb_build_array(jsonb_build_object('asset_id', ?::text))
			 WHERE blockchain_id = ? AND revision = 1`, f.second, f.blockchainID)
	})
	return f
}

// A call from from in a new canonical block at position, decoded by the real decoder.
func (f evmArrivals) payAt(
	t *testing.T, position int64, from string, logs []chainevm.LogObservation, internal []chainevm.InternalTransfer,
) canonical.Transaction {
	t.Helper()
	return f.observe(t, position, chainevm.Observation{From: from, To: new(f.caller), ValueAtomic: "0", Logs: logs,
		InternalTransfers: internal})
}

func (f evmArrivals) observe(t *testing.T, position int64, observation chainevm.Observation) canonical.Transaction {
	t.Helper()
	blockHash := fmt.Sprintf("0x%064x", position+0xa11)
	blockID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		VALUES (?, ?, ?, ?, ?, now(), 'canonical')`,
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

// Writes the transaction as the scanner, moves the live checkpoint past its block and drains the confirmation
// worker, all as the runtime role.
func (f evmArrivals) confirmPayment(t *testing.T, transaction canonical.Transaction) uuid.UUID {
	t.Helper()
	transactionID := writeAsScanner(t, f.db, f.blockchainID, transaction, f.addressMode())
	f.drain(t, transaction.Block)
	return transactionID
}

func (f evmArrivals) drain(t *testing.T, block canonical.BlockReference) {
	t.Helper()
	f.drainStream(t, chainevm.Stream, block)
}

func (f evmArrivals) drainStream(t *testing.T, stream string, block canonical.BlockReference) {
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
		processor, err := NewProcessor(runtime, "arrivals-test")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Drain(t.Context(), processor, f.blockchainID, stream, 50); err != nil {
			t.Fatalf("drain the confirmation worker: %v", err)
		}
	})
}

// As AdmitAsset leaves a token: decoded, with every capability off until EnableAsset.
func (f evmArrivals) admit(t *testing.T, asset uuid.UUID) {
	t.Helper()
	mustExec(t, f.db, `
		UPDATE chain_assets
		   SET state = 'pending_validation', reason_code = 'admitted_pending_validation', deposit_enabled = false,
		       withdraw_enabled = false, verified_position = NULL
		 WHERE id = ?`, asset)
}

// EnableAsset as the route runs it.
func (f evmArrivals) enable(t *testing.T, asset uuid.UUID) {
	t.Helper()
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if _, err := ops.EnableAsset(t.Context(), runtime, enableRequest(f.blockchainID, asset)); err != nil {
			t.Fatalf("EnableAsset: %v", err)
		}
	})
}

// The block the fixture wrote at position.
func (f evmArrivals) block(t *testing.T, position int64) canonical.BlockReference {
	t.Helper()
	var block struct {
		ID   uuid.UUID `gorm:"column:id"`
		Hash string    `gorm:"column:block_hash"`
	}
	if err := f.db.Raw(`SELECT id, block_hash FROM chain_blocks
	                     WHERE blockchain_id = ? AND position = ? AND status = 'canonical'`, f.blockchainID, position).
		Scan(&block).Error; err != nil || block.ID == uuid.Nil {
		t.Fatalf("load block %d: %v", position, err)
	}
	return canonical.BlockReference{ID: &block.ID, Position: position, Hash: block.Hash}
}

// A base58check address made of one repeated byte, and its TVM topic.
func tronAddress(t *testing.T, fill byte) (string, string) {
	t.Helper()
	parsed, err := tronaddress.NewTronAddressFromBytes(append([]byte{0x41}, bytes.Repeat([]byte{fill}, 20)...))
	if err != nil {
		t.Fatal(err)
	}
	return parsed.String(), "0x" + strings.Repeat("0", 24) + strings.Repeat(fmt.Sprintf("%02x", fill), 20)
}

// A Tron network: the treasury and the customers T1 and T2. Addresses are base58check and case significant, matched
// exactly.
type tronArrivals struct {
	db                          *gorm.DB
	blockchainID, native, token uuid.UUID
	contract, treasury          string
	stranger, strangerTopic     string
	addresses, topics           map[string]string
	customers, wallets          map[string]uuid.UUID
	decoder                     *chaintron.Decoder
}

func seedTronArrivals(t *testing.T) tronArrivals {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	f := tronArrivals{db: db, blockchainID: uuid.New(), addresses: map[string]string{}, topics: map[string]string{},
		customers: map[string]uuid.UUID{}, wallets: map[string]uuid.UUID{}}
	chainID, coinID := uuid.New(), uuid.New()
	suffix := f.blockchainID.String()[:8]
	f.native = provisioning.DeriveCanonicalAssetID(f.blockchainID, "native")
	f.contract, _ = tronAddress(t, 0x7c)
	f.token = provisioning.DeriveCanonicalAssetID(f.blockchainID, "tron:trc20:"+f.contract)
	f.treasury, _ = tronAddress(t, 0x70)
	f.stranger, f.strangerTopic = tronAddress(t, 0x5e)
	mustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Tronix', 'TRX')`,
		coinID, "trx-"+suffix)
	mustExec(t, db, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
	                 VALUES (?, ?, 'Tron', 'TRX', ?, true)`, chainID, "tron-"+suffix, coinID)
	mustExec(t, db, `INSERT INTO blockchains (id, chain_id, name, symbol, network) VALUES (?, ?, 'Tron', 'TRX', ?)`,
		f.blockchainID, chainID, string(models.TronTestnetNile))
	mustExec(t, db, `
		INSERT INTO asset_allowlist_revisions (
			blockchain_id, revision, manifest, content_hash, created_by, activated_at
		) VALUES (?, 1, jsonb_build_array(jsonb_build_object('asset_id', ?::text),
		          jsonb_build_object('asset_id', ?::text)), ?, 'tron-arrivals-test', now())`,
		f.blockchainID, f.native, f.token, "sha256:tron-arrivals-"+suffix)
	if err := provisioning.Seed(t.Context(), db, []provisioning.Network{{
		BlockchainID: f.blockchainID, Namespace: "tron", Reference: "0xcd8690dc", NativeDecimals: 6,
		RequiredConfirmations: 1, ProvisioningReason: "tron arrivals test", VerificationSource: "test",
	}}, "tron-arrivals-test"); err != nil {
		t.Fatalf("provision the network: %v", err)
	}
	mustExec(t, db, `
		INSERT INTO chain_assets (
			id, blockchain_id, coin_id, asset_key, standard, amount_model, decimals, identity, registered_revision,
			state, deposit_enabled, withdraw_enabled, verified_position
		) VALUES (?, ?, ?, ?, 'tron_trc20', 'atomic_integer', 6, jsonb_build_object('contract_address', ?::text), 1,
		          'active', true, true, 0)`,
		f.token, f.blockchainID, coinID, "tron:trc20:"+f.contract, f.contract)
	metaID := uuid.New()
	testutil.SeedCustodyRoot(t, db, metaID, f.blockchainID, f.treasury)
	for index, customer := range []struct {
		name string
		fill byte
	}{{"treasury", 0x70}, {"t1", 0x71}, {"t2", 0x72}} {
		address, topic := tronAddress(t, customer.fill)
		walletID := uuid.New()
		mustExec(t, db, `
			INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, now(), now())`, walletID, address, metaID, index,
			fmt.Sprintf("m/44'/195'/0'/0/%d", index))
		f.addresses[customer.name], f.topics[customer.name], f.wallets[customer.name] = address, topic, walletID
		if customer.name == "treasury" {
			continue
		}
		depositID := uuid.New()
		mustExec(t, db, `
			INSERT INTO deposit_wallets (
				id, blockchain_id, wallet_id, external_id, actual_address_type, address,
				status, requested_by, history_sync_status, history_sync_completed_at
			) VALUES (?, ?, ?, ?, 'tron_base58check', ?, 'active', 'tron-test',
			          'completed', now())`,
			depositID, f.blockchainID, walletID, "customer-"+customer.name, address)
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
func (f tronArrivals) confirm(t *testing.T, position int64, from string, observation chaintron.Observation) uuid.UUID {
	t.Helper()
	transactionID := f.write(t, position, from, observation)
	f.drain(t, position)
	return transactionID
}

// The same, left unconfirmed.
func (f tronArrivals) write(t *testing.T, position int64, from string, observation chaintron.Observation) uuid.UUID {
	t.Helper()
	return writeAsScanner(t, f.db, f.blockchainID, f.observe(t, position, from, observation))
}

// The transaction from signed at position, decoded as the scanner would, its block stored but the transaction not.
func (f tronArrivals) observe(
	t *testing.T, position int64, from string, observation chaintron.Observation,
) canonical.Transaction {
	t.Helper()
	blockHash, blockID := fmt.Sprintf("%064x", position+0x7e0), uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		VALUES (?, ?, ?, ?, ?, now(), 'canonical')`,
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
	return transaction
}

// The scanner's write of transaction inside tx.
func (f tronArrivals) writeIn(tx *gorm.DB, transaction canonical.Transaction) error {
	writer, err := canonical.NewWriter(tx)
	if err != nil {
		return err
	}
	_, err = writer.WriteTx(context.Background(), tx, canonical.Batch{
		BlockchainID: f.blockchainID, AllowlistRevision: 1, Source: models.ChainEventSourceNode,
		Provider: "writer-race:test", Status: models.ChainEventStatusCanonical,
		Finality: models.ChainFinalityProvisional, ObservedAt: time.Now().UTC().Truncate(time.Microsecond),
		ObservationMeta: []byte(`{"rpc":"writer-race"}`), Transactions: []canonical.Transaction{transaction},
	})
	return err
}

// TRX from treasury, or any sender, to to.
func trxTransfer(to, sun string) chaintron.Observation {
	return chaintron.Observation{ContractType: chaintron.ContractTypeTransfer, To: &to, ValueSun: sun}
}

// A TRC-20 Transfer of atomic token units between two topics, in a call to contract.
func (f tronArrivals) tokenTransfer(fromTopic, toTopic string, atomic int64) chaintron.Observation {
	contract := f.contract
	return chaintron.Observation{ContractType: chaintron.ContractTypeTriggerSmart, To: &contract, ValueSun: "0",
		Logs: []chaintron.LogObservation{{ContractAddress: f.contract, LogIndex: 0, Data: fmt.Sprintf("0x%064x", atomic),
			Topics: []string{chaintron.TRC20TransferTopic, fromTopic, toTopic}}}}
}

func (f tronArrivals) drain(t *testing.T, position int64) {
	t.Helper()
	fixture := evmArrivals{db: f.db, blockchainID: f.blockchainID}
	fixture.drainStream(t, lateLinkStream, fixture.block(t, position))
}

// TRX the ledger nets at customer's address, and what the address holds as the console reads it.
func (f tronArrivals) trxAt(t *testing.T, customer string) (ledgerNet, held string) {
	t.Helper()
	if err := f.db.Raw(`
		SELECT trim_scale(COALESCE(sum(CASE posting.direction WHEN 'credit' THEN posting.amount ELSE -posting.amount END),
		                           0))::text,
		       (SELECT trim_scale(confirmed_amount)::text FROM wallet_asset_balances
		         WHERE wallet_id = ? AND chain_asset_id = ?)
		  FROM ledger_postings AS posting JOIN chain_effects AS effect ON effect.id = posting.chain_effect_id
		 WHERE effect.address = ? AND effect.chain_asset_id = ?`, f.wallets[customer], f.native, f.addresses[customer],
		f.native).Row().Scan(&ledgerNet, &held); err != nil {
		t.Fatal(err)
	}
	return ledgerNet, held
}

func (f tronArrivals) scalarText(t *testing.T, query string, args ...any) string {
	t.Helper()
	var value string
	if err := f.db.Raw(query, args...).Row().Scan(&value); err != nil {
		t.Fatal(err)
	}
	return value
}

// A login as fiatless_runtime of its own, for a second actor in a race.
func runtimeConnection(t *testing.T, owner *gorm.DB) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, owner, testutil.PostgresRuntimeRole)), &gorm.Config{})
	if err != nil {
		t.Fatalf("open a runtime connection: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

// pg_stat_activity hides another role's wait events from the schema owner; pg_locks does not.
func waitForBlockedSession(t *testing.T, db *gorm.DB) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int64
		if err := db.Raw(`
			SELECT count(*) FROM pg_locks AS lock JOIN pg_stat_activity AS session ON session.pid = lock.pid
			 WHERE NOT lock.granted AND session.datname = current_database()`).Row().Scan(&waiting); err != nil {
			t.Fatalf("read pg_locks: %v", err)
		}
		if waiting > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("nothing waited behind the held transaction")
}

func waitFor(t *testing.T, what string, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("%s never returned", what)
	}
}
