package evmsweep

import (
	"context"
	"crypto/ecdsa"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
	"fiatless/internal/tronoutbound"
	tronaddress "fiatless/pkg/blockchains/tron/address"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// This file drives a real Tron sweep, end to end and against Postgres, to the
// point where the chain has answered — and then answers BOTH ways.
//
// Every other Tron sweep test in this package either checks a pure function or
// proves a raw query parses. None of them could see P0.5, because P0.5 is not a
// query that fails: it is a query that succeeds and then ignores what it read.

const (
	tronSweepFixtureProject   = "00000000-0000-0000-0000-000000000001"
	tronSweepFixtureReference = "0x2b6653dc"
	tronSweepFixtureOwner     = "tron-sweep-settlement-test"
)

type tronSweepKey struct {
	key     *ecdsa.PrivateKey
	address string
}

func (k *tronSweepKey) Address() string { return k.address }

func (k *tronSweepKey) Sign(digest []byte) ([]byte, error) {
	return crypto.Sign(digest, k.key)
}

func newTronSweepKey(t *testing.T) *tronSweepKey {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := tronaddress.NewTronAddressFromPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return &tronSweepKey{key: key, address: parsed.String()}
}

// tronSweepFixtureResolver hands back the deposit wallet's own key. Production
// derives it from the mnemonic; here it is generated, and the fixture writes the
// SAME address into deposit_wallets, so a resolver that returned the wrong key
// would be caught by the signing boundary rather than quietly signing.
type tronSweepFixtureResolver struct{ key *tronSweepKey }

func (r tronSweepFixtureResolver) ResolveTronSourceSigner(
	_ context.Context, identity SourceSignerIdentity,
) (ResolvedTronSourceSigner, error) {
	if identity.SourceAddress != r.key.address {
		return ResolvedTronSourceSigner{}, ErrSourceSignerMismatch
	}
	signer, err := tronoutbound.NewKeySigner(r.key.key)
	if err != nil {
		return ResolvedTronSourceSigner{}, err
	}
	return NewResolvedTronSourceSigner(
		signer, "local://fiatless-test/tron/sweep", "version-1",
	)
}

type tronSweepFixture struct {
	db           *gorm.DB
	store        *Store
	executions   *ExecutionStore
	worker       *TronSweepWorker
	blockchainID uuid.UUID
	assetID      uuid.UUID
	projectID    uuid.UUID
	accountID    uuid.UUID
	sessionID    uuid.UUID
	deposit      *tronSweepKey
	treasury     *tronSweepKey
	depositRowID uuid.UUID
	metaID       uuid.UUID
	blockID      uuid.UUID
	policyID     uuid.UUID
	suffix       string
}

func mustExecSweep(t *testing.T, db *gorm.DB, query string, args ...any) {
	t.Helper()
	if err := db.Exec(query, args...).Error; err != nil {
		t.Fatalf("seed failed: %v\nquery: %s", err, strings.TrimSpace(query))
	}
}

func (f tronSweepFixture) scalar(t *testing.T, query string, args ...any) int64 {
	t.Helper()
	var count int64
	if err := f.db.Raw(query, args...).Scan(&count).Error; err != nil {
		t.Fatalf("count: %v\nquery: %s", err, strings.TrimSpace(query))
	}
	return count
}

func (f tronSweepFixture) text(t *testing.T, query string, args ...any) string {
	t.Helper()
	var value string
	if err := f.db.Raw(query, args...).Scan(&value).Error; err != nil {
		t.Fatalf("read: %v\nquery: %s", err, strings.TrimSpace(query))
	}
	return value
}

func tronSweepPolicies(t *testing.T) PolicySet {
	t.Helper()
	set, err := NewPolicySet([]AssetPolicy{{
		Namespace: TronProfile.Namespace, Reference: tronSweepFixtureReference,
		AssetKey: "native", MinimumSweepAmount: "0.000001", RetainAmount: "0",
	}})
	if err != nil {
		t.Fatalf("build the Tron sweep policy set: %v", err)
	}
	return set
}

// newTronSweepFixture provisions a canonical Tron network with one funded
// deposit wallet and returns a worker wired to it.
//
// The deposit's balance is a REAL chain_effect, never a hardcoded observation
// row: the confirmed-effects sum is the authoritative figure a plan is built
// from, and a fixture that writes the number directly cannot tell a correct sum
// from one that matches nothing and returns zero.
func newTronSweepFixture(t *testing.T) *tronSweepFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	treasury, deposit := newTronSweepKey(t), newTronSweepKey(t)

	projectID := uuid.MustParse(tronSweepFixtureProject)
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	assetID := provisioning.DeriveCanonicalAssetID(blockchainID, "native")

	mustExecSweep(t, db, `
		INSERT INTO coins (id, code, name, symbol, is_active)
		VALUES (?, ?, 'Tronix', 'TRX', true)`, coinID, "trx-"+suffix)
	mustExecSweep(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Tron', 'TRX', ?, true)`, chainID, "tron-"+suffix, coinID)
	mustExecSweep(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'Tron sweep settlement test', 'TRX', ?)`,
		blockchainID, chainID, string(models.TronTestnetNile))

	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: TronProfile.Namespace,
		Reference: tronSweepFixtureReference,
		// One confirmation: this fixture's chain is two blocks deep, and a policy
		// demanding more depth than exists refuses before any address predicate
		// runs.
		NativeDecimals: 6, RequiredConfirmations: 1,
		ProvisioningReason: "tron sweep settlement test", VerificationSource: "test",
		SweepEnabled: true,
	}}, tronSweepFixtureOwner); err != nil {
		t.Fatalf("provision canonical Tron configuration: %v", err)
	}
	mustExecSweep(t, db, `
		INSERT INTO chain_signer_bindings (
			blockchain_id, signer_profile, derivation_scheme, coin_type,
			main_address, main_derivation_path, activated_at,
			created_by, change_reason, created_at
		) VALUES (?, 'tron-sweep', 'bip44', 195, ?, ?, now(), ?, 'test binding', now())`,
		blockchainID, treasury.Address(), "m/44'/195'/0'/0/0", tronSweepFixtureOwner)

	blockHash := "0x" + strings.Repeat("ab", 32)
	blockID, checkpointID := uuid.New(), uuid.New()
	mustExecSweep(t, db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, 1, ?, ?, now(), 'canonical', 'finalized', now(), now())`,
		blockID, blockchainID, blockHash, "0x"+strings.Repeat("cd", 32))
	var head struct {
		PolicyID uuid.UUID `gorm:"column:policy_id"`
	}
	if err := db.Raw(`
		SELECT policy_id FROM confirmation_policy_heads WHERE blockchain_id = ?
	`, blockchainID).Scan(&head).Error; err != nil || head.PolicyID == uuid.Nil {
		t.Fatalf("load the confirmation policy head: id=%s err=%v", head.PolicyID, err)
	}
	policyID := head.PolicyID
	mustExecSweep(t, db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, allowlist_revision, version, next_position,
			last_block_id, last_block_hash, observed_position, observed_hash,
			node_heads_observed_at, last_successful_scan_at, scanner_stale,
			scanner_lag, created_at, updated_at
		) VALUES (?, ?, ?, 1, 1, 2, ?, ?, 1, ?, now(), now(), false, 0, now(), now())`,
		checkpointID, blockchainID, TronProfile.CheckpointStream,
		blockID, blockHash, blockHash)

	metaID, treasuryWalletID, depositWalletRowID := uuid.New(), uuid.New(), uuid.New()
	mustExecSweep(t, db, `
		INSERT INTO wallet_meta (id, main_wallet, blockchain_id)
		VALUES (?, ?, ?)`, metaID, treasury.Address(), blockchainID)
	mustExecSweep(t, db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path,
			created_at, updated_at)
		VALUES (?, ?, ?, 0, ?, now(), now())`,
		treasuryWalletID, treasury.Address(), metaID, "m/44'/195'/0'/0/0")
	mustExecSweep(t, db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path,
			created_at, updated_at)
		VALUES (?, ?, ?, 1, ?, now(), now())`,
		depositWalletRowID, deposit.Address(), metaID, "m/44'/195'/0'/0/1")

	accountID := uuid.New()
	mustExecSweep(t, db, `
		INSERT INTO project_asset_accounts (
			id, project_id, blockchain_id, chain_asset_id, status, metadata
		) VALUES (?, ?, ?, ?, 'active', '{"tron_sweep_test":true}'::jsonb)`,
		accountID, projectID, blockchainID, assetID)

	// A starting balance so the fee hold has something to reserve against. It is
	// an operator adjustment rather than a chain effect because the deposit's own
	// effect below is what the OBSERVATION must find, and giving it a posting too
	// would let a broken observation pass on the wrong row.
	auditID := uuid.New()
	mustExecSweep(t, db, `
		INSERT INTO audit_events (
			id, project_id, actor_type, actor_id, action, target_type, target_id,
			metadata, occurred_at, created_at
		) VALUES (?, ?, 'system', ?, 'tron.balance.seed', 'project_asset_account',
			?, '{}'::jsonb, now(), now())`,
		auditID, projectID, tronSweepFixtureOwner, accountID.String())
	mustExecSweep(t, db, `
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, project_id, blockchain_id, chain_asset_id,
			direction, amount, raw_amount, role, source_type, audit_event_id,
			created_by, effective_at, created_at
		) VALUES (?, ?, ?, ?, ?, 'credit', 100::numeric, '100', 'adjustment',
			'operator_adjustment', ?, ?, now(), now())`,
		uuid.New(), accountID, projectID, blockchainID, assetID, auditID,
		tronSweepFixtureOwner)

	depositID := uuid.New()
	mustExecSweep(t, db, `
		INSERT INTO deposit_wallets (
			id, project_id, blockchain_id, wallet_id, external_id,
			requested_address_type, actual_address_type, address, status,
			history_sync_status, history_sync_completed_at, max_attempts,
			next_attempt_at, requested_by, completed_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, 'tron_base58check', 'tron_base58check', ?,
			'active', 'completed', now() - interval '2 minutes', 10, NULL, ?,
			now() - interval '2 minutes', now() - interval '3 minutes',
			now() - interval '2 minutes')`,
		depositID, projectID, blockchainID, depositWalletRowID,
		"tron-sweep-"+suffix, deposit.Address(), tronSweepFixtureOwner)
	mustExecSweep(t, db, `
		INSERT INTO deposit_wallet_requested_assets (
			deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision, created_at
		) VALUES (?, ?, ?, 1, now() - interval '3 minutes')`,
		depositID, blockchainID, assetID)

	fixture := &tronSweepFixture{
		db: db, blockchainID: blockchainID, assetID: assetID, projectID: projectID,
		accountID: accountID, deposit: deposit, treasury: treasury,
		depositRowID: depositWalletRowID, metaID: metaID, blockID: blockID,
		policyID: policyID, suffix: suffix,
	}
	fixture.creditDeposit(t, "10")

	policies := tronSweepPolicies(t)
	store, err := NewStore(db, policies)
	if err != nil {
		t.Fatal(err)
	}
	executions, err := NewTronExecutionStore(
		db, policies, tronSweepFixtureResolver{key: deposit},
	)
	if err != nil {
		t.Fatal(err)
	}
	node := stubTronNode{
		reference: tronSweepFixtureReference,
		// Above the confirmed balance, which is the only direction a Tron head
		// read may differ in.
		balance:        big.NewInt(20_000_000),
		prices:         TronFeePrices{BandwidthPerByte: 1000, EnergyPerUnit: 420},
		referenceBlock: tronoutbound.ReferenceBlock{Number: 1, ID: make([]byte, 32)},
	}
	observation, err := NewTronObservationNetwork(
		blockchainID, tronSweepFixtureReference, "tron-sweep-grpc", node,
	)
	if err != nil {
		t.Fatal(err)
	}
	planning, err := NewTronPlanningNetwork(
		blockchainID, tronSweepFixtureReference, "tron-sweep-grpc", node,
		TronFeePolicyDigest(),
	)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := NewTronSweepWorker(
		store, executions, observation, planning,
		&stubTronBroadcaster{accepted: true, code: "SUCCESS"},
		TronSweepWorkerConfig{
			Owner: tronSweepFixtureOwner, LeaseDuration: 2 * time.Minute,
			PlanningPageSize: 50, NodeTimeout: 20 * time.Second,
			BroadcastTimeout: 15 * time.Second,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	fixture.store, fixture.executions, fixture.worker = store, executions, worker
	return fixture
}

// creditDeposit posts one confirmed inbound transfer to the deposit address, in
// Tron's exact base58check form — canonical ingestion composes its writer with
// AddressExact, so nothing folds the case on the way in.
func (f *tronSweepFixture) creditDeposit(t *testing.T, amount string) {
	t.Helper()
	key := uuid.New().String()[:8]
	blockHash := "0x" + strings.Repeat("ab", 32)
	txID, eventID := uuid.New(), uuid.New()
	// The WHOLE key is repeated, not its first two characters. Two characters is
	// 256 distinct hashes, and this helper is called twice by the
	// sweeps-again-after-its-session-closes test, so
	// uq_chain_transactions_chain_hash rejected the seed roughly one run in 256
	// with a "duplicate key" failure inside a fixture that looks nothing like the
	// property under test. That flake also corrupted a mutation audit of this
	// package: a single-FAIL run made two guards look COVERED that were not.
	txHash := "0x" + strings.Repeat(key, 8)
	mustExecSweep(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, effective_policy_id, effective_policy_version,
			confirmation_mode, required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, 1, ?, 'confirmed', ?, 1, 'count', 1, 1, 0, 100,
			now(), now(), false, now(), now())`,
		txID, f.blockchainID, txHash, f.blockID,
		blockHash, f.policyID)
	mustExecSweep(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, event_key,
			tx_id, event_kind, source, status, finality, allowlist_revision,
			event_time, created_at, updated_at, chain_transaction_id
		) VALUES (?, ?, ?, 1, ?, ?, ?, 'transfer', 'node', 'canonical',
			'finalized', 1, now(), now(), now(), ?)`,
		eventID, f.blockchainID, f.blockID, blockHash,
		"tron-credit-"+key, txHash, txID)
	mustExecSweep(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			wallet_id, address, amount, raw_amount, kind, created_at
		) VALUES (?, ?, ?, ?, 0, ?, ?, ?, ?::numeric, ?, 'balance_delta', now())`,
		uuid.New(), f.blockchainID, eventID, "tron-credit-effect-"+key, f.assetID,
		f.depositRowID, f.deposit.Address(), amount, amount)
}

// sweepToReservation runs the lane up to and including the fee hold, which is
// the state in which a preparation is claimable. It stops short of signing.
func (f *tronSweepFixture) sweepToReservation(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	if err := f.worker.QueueSessions(ctx); err != nil {
		t.Fatalf("queue the Tron sweep session: %v", err)
	}
	lease, err := f.store.ClaimPlanningForNetworks(
		ctx, "tron-planner", time.Minute, []uuid.UUID{f.blockchainID},
	)
	if err != nil || lease == nil {
		t.Fatalf("claim planning: lease=%v err=%v", lease, err)
	}
	if _, err := f.store.AdvancePlanningPage(ctx, *lease, 50); err != nil {
		t.Fatalf("advance planning: %v", err)
	}
	f.sessionID = lease.SessionID
	if err := f.worker.ReserveNext(ctx); err != nil {
		t.Fatalf("reserve the Tron sweep: %v", err)
	}
	if got := f.scalar(t, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE blockchain_id = ? AND status = 'active'
	`, f.blockchainID); got != 1 {
		t.Fatalf("reservation did not hold a fee: %d active holds", got)
	}
}

// sweepToBroadcast runs the real lane: open the session, enrol the wallet,
// observe and plan and hold the fee, then sign and send. It returns the exact
// signed hash, which is the only handle settlement joins on.
func (f *tronSweepFixture) sweepToBroadcast(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	f.sweepToReservation(t)
	if err := f.worker.ProcessNext(ctx); err != nil {
		t.Fatalf("broadcast the Tron sweep: %v", err)
	}
	hash := f.text(t, `
		SELECT intent.tx_hash
		  FROM evm_sweep_signed_transaction_intents AS intent
		  JOIN evm_sweep_leg_executions AS execution
		    ON execution.id = intent.evm_sweep_leg_execution_id
		 WHERE execution.blockchain_id = ? AND execution.status = 'broadcast'
	`, f.blockchainID)
	if !strings.HasPrefix(hash, "0x") || len(hash) != 66 {
		t.Fatalf("no broadcast Tron sweep intent: %q", hash)
	}
	return hash
}

// observeOutcome ingests the confirmed transaction the signed intent named, with
// the fee Tron charges either way. `succeeded=false` is a contractRet of REVERT
// or OUT_OF_ENERGY: included, charged, delivered nothing — and the decoder emits
// the fee event for exactly that case, which is why it is seeded here too.
func (f *tronSweepFixture) observeOutcome(
	t *testing.T, txHash string, feeSun int64, succeeded bool,
) {
	t.Helper()
	blockHash := "0x" + strings.Repeat("5b", 32)
	blockID := uuid.New()
	mustExecSweep(t, f.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, 42, ?, ?, now(), 'canonical', 'finalized', now(), now())`,
		blockID, f.blockchainID, blockHash, "0x"+strings.Repeat("5c", 32))

	var required, version int
	if err := f.db.Raw(`
		SELECT policy.required_confirmation_count, policy.version
		  FROM confirmation_policy_heads AS head
		  JOIN confirmation_policies AS policy ON policy.id = head.policy_id
		 WHERE head.blockchain_id = ?
	`, f.blockchainID).Row().Scan(&required, &version); err != nil {
		t.Fatalf("load the confirmation policy: %v", err)
	}
	txID, eventID, effectID := uuid.New(), uuid.New(), uuid.New()
	feeDisplay := decimal.NewFromInt(feeSun).Shift(-6).String()
	mustExecSweep(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, succeeded, sender_address, fee, raw_fee,
			effective_policy_id, effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, 42, ?, 'confirmed', ?, ?, ?::numeric, ?, ?, ?,
			'count', ?, ?, 0, 100, now(), now(), false, now(), now())`,
		txID, f.blockchainID, txHash, blockID, blockHash, succeeded,
		f.deposit.Address(), feeDisplay, feeDisplay, f.policyID, version,
		required, required)
	mustExecSweep(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash,
			chain_transaction_id, event_key, tx_id, event_kind, source, status,
			finality, allowlist_revision, event_time, created_at, updated_at
		) VALUES (?, ?, ?, 42, ?, ?, ?, ?, 'tron_transaction_fee', 'node',
			'canonical', 'finalized', 1, now(), now(), now())`,
		eventID, f.blockchainID, blockID, blockHash, txID,
		"tron:"+txHash+":fee", txHash)
	mustExecSweep(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			wallet_id, address, amount, raw_amount, kind, created_at
		) VALUES (?, ?, ?, ?, 0, ?, ?, ?, (-?::numeric), ?, 'fee', now())`,
		effectID, f.blockchainID, eventID, "payer:"+f.deposit.Address(),
		f.assetID, f.depositRowID, f.deposit.Address(), feeDisplay,
		"-"+feeDisplay)
	// The posting canonical ingestion writes for that effect. Settlement consumes
	// the hold against THIS row, and refuses to charge anything without it.
	mustExecSweep(t, f.db, `
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, project_id, blockchain_id, chain_asset_id,
			direction, amount, raw_amount, role, source_type, chain_effect_id,
			created_by, effective_at, created_at
		) VALUES (?, ?, ?, ?, ?, 'debit', ?::numeric, ?, 'network_fee',
			'chain_effect', ?, ?, now(), now())`,
		uuid.New(), f.accountID, f.projectID, f.blockchainID, f.assetID,
		feeDisplay, feeDisplay, effectID, tronSweepFixtureOwner)
}

// TestAFailedTronSweepLegNeverSettles is P0.5.
//
// SettleNextCanonicalSweep claimed on `transaction.succeeded IS NOT NULL` and
// then never read the verdict. IS NOT NULL is true for FALSE, so a Tron
// REVERT/OUT_OF_ENERGY — a transaction that entered a block, burned its
// bandwidth and energy, and moved nothing — was marked `settled`, exactly like a
// sweep that delivered. On a two-leg TRC-20 plan `settled` is the ONLY signal
// gasTopUpLegSettled reads, so the token leg would then be released to sign
// against a source address the failed top-up never funded.
func TestAFailedTronSweepLegNeverSettles(t *testing.T) {
	fixture := newTronSweepFixture(t)
	hash := fixture.sweepToBroadcast(t)
	fixture.observeOutcome(t, hash, 100_000, false)

	result, err := fixture.executions.SettleNextCanonicalSweep(
		context.Background(), tronSweepFixtureOwner, []uuid.UUID{fixture.blockchainID},
	)
	if err != nil {
		t.Fatalf("settle the failed Tron sweep: %v", err)
	}
	// THE DEFECT, stated as a row count and asserted first: `settled` is what
	// unlocks a dependent leg, and it is the durable row rather than the returned
	// struct that decides whether the token leg becomes claimable.
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_leg_executions
		 WHERE blockchain_id = ? AND status = 'settled'
	`, fixture.blockchainID); got != 0 {
		t.Fatalf("%d reverted Tron sweep legs reached 'settled'", got)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_leg_executions
		 WHERE blockchain_id = ? AND status = 'operator_attention'
		   AND attention_reason_code = 'protocol_execution_failed'
		   AND attention_requested_at IS NOT NULL
	`, fixture.blockchainID); got != 1 {
		t.Fatalf("the failed leg was not parked with a stated reason (%d parked)", got)
	}
	if !result.Failed {
		t.Fatal("a reverted Tron sweep was not reported as failed")
	}

	// The fee was really burned, so it is really charged: an immutable settlement
	// row against the hold, and the hold closed against that exact posting.
	if got := fixture.scalar(t, `
		SELECT count(*)
		  FROM evm_sweep_fee_settlements AS settlement
		  JOIN project_asset_postings AS posting
		    ON posting.id = settlement.project_asset_posting_id
		 WHERE settlement.blockchain_id = ? AND posting.role = 'network_fee'
		   AND posting.direction = 'debit' AND settlement.amount = posting.amount
	`, fixture.blockchainID); got != 1 {
		t.Fatal("the burned fee was not charged against the hold")
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE blockchain_id = ? AND status = 'consumed'
		   AND settlement_posting_id IS NOT NULL
	`, fixture.blockchainID); got != 1 {
		t.Fatal("the fee hold did not close against the posting it charged")
	}

	// And the address goes back on the market: nothing was swept, so a later
	// round has to be able to plan it again.
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_items
		 WHERE blockchain_id = ? AND status = 'settled'
	`, fixture.blockchainID); got != 1 {
		t.Fatal("the item did not leave the active sweep lane")
	}
}

// TestASuccessfulTronSweepStillSettles is the other half, and it is what stops
// the fix above from being "refuse everything".
//
// Without it, reading the verdict backwards — or refusing every confirmed leg —
// would pass the failure test and silently break every real sweep.
func TestASuccessfulTronSweepStillSettles(t *testing.T) {
	fixture := newTronSweepFixture(t)
	hash := fixture.sweepToBroadcast(t)
	fixture.observeOutcome(t, hash, 100_000, true)

	result, err := fixture.executions.SettleNextCanonicalSweep(
		context.Background(), tronSweepFixtureOwner, []uuid.UUID{fixture.blockchainID},
	)
	if err != nil {
		t.Fatalf("settle the successful Tron sweep: %v", err)
	}
	if !result.Settled || !result.ItemSettled || result.Failed {
		t.Fatalf("a successful Tron sweep settled as %+v", result)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_leg_executions
		 WHERE blockchain_id = ? AND status = 'settled'
	`, fixture.blockchainID); got != 1 {
		t.Fatal("the successful leg did not settle")
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_leg_executions
		 WHERE blockchain_id = ? AND status = 'operator_attention'
	`, fixture.blockchainID); got != 0 {
		t.Fatal("a successful leg was parked for an operator")
	}
}

// TestATronAddressSweepsAgainAfterItsSessionCloses is U5 item 3.
//
// Tron shares sweepSessionCandidates, which requires `completed_at IS NULL` —
// but nothing on the Tron path ever wrote that column, so the first tick enrolled
// the wallets that existed at that instant (planning_cutoff_at is frozen at
// creation) and no later deposit was ever swept. The lane looked fixed: the
// shared selector had the right predicate and no writer.
func TestATronAddressSweepsAgainAfterItsSessionCloses(t *testing.T) {
	fixture := newTronSweepFixture(t)
	ctx := context.Background()
	hash := fixture.sweepToBroadcast(t)
	fixture.observeOutcome(t, hash, 100_000, true)
	if _, err := fixture.executions.SettleNextCanonicalSweep(
		ctx, tronSweepFixtureOwner, []uuid.UUID{fixture.blockchainID},
	); err != nil {
		t.Fatalf("settle the first Tron sweep: %v", err)
	}
	first := fixture.sessionID

	// A second deposit arrives at the same address, and the round runs again.
	fixture.creditDeposit(t, "7")
	if err := fixture.worker.QueueSessions(ctx); err != nil {
		t.Fatalf("queue the second Tron sweep round: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_sessions
		 WHERE blockchain_id = ? AND id = ? AND completed_at IS NOT NULL
	`, fixture.blockchainID, first); got != 1 {
		t.Fatal("the finished Tron sweep session never closed its enrolment window")
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_sessions
		 WHERE blockchain_id = ? AND id <> ? AND completed_at IS NULL
	`, fixture.blockchainID, first); got != 1 {
		t.Fatal("no second Tron sweep session opened for the same asset")
	}

	// And the same address is enrolled again, which the per-asset lane index only
	// allows because the first item left 'reserved'.
	lease, err := fixture.store.ClaimPlanningForNetworks(
		ctx, "tron-planner-2", time.Minute, []uuid.UUID{fixture.blockchainID},
	)
	if err != nil || lease == nil {
		t.Fatalf("claim the second planning round: lease=%v err=%v", lease, err)
	}
	if _, err := fixture.store.AdvancePlanningPage(ctx, *lease, 50); err != nil {
		t.Fatalf("advance the second planning round: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_items
		 WHERE blockchain_id = ? AND session_id = ? AND status = 'queued'
		   AND source_address = ?
	`, fixture.blockchainID, lease.SessionID, fixture.deposit.Address()); got != 1 {
		t.Fatal("the swept address was not enrolled by the second round")
	}
}
