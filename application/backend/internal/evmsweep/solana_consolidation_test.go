package evmsweep

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/models"
	"fiatless/internal/solanaoutbound"
	"fiatless/internal/testutil"

	"github.com/gagliardetto/solana-go"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// This file drives a real Solana consolidation, end to end and against
// Postgres — SOL and SPL, with the treasury's token account both present and
// absent — to the point where the cluster has answered, and then answers BOTH
// ways.
//
// Nothing here injects a worker, a signer or a prepared attempt. Every step goes
// through the same store methods the composed lane calls, because a test that
// hands the lane its own evidence proves nothing about whether the lane can
// reach that evidence.

const (
	solanaSweepFixtureProject = "00000000-0000-0000-0000-000000000001"
	// The CAIP-2 reference: the first 32 characters of the cluster's base58
	// genesis hash. It is NOT the chain code, and confusing the two yields a
	// policy that matches no network and a lane that consolidates nothing.
	solanaSweepFixtureReference = "EtWTRABZaYq6iMfeYKouRu166VU2xqa1"
	solanaSweepFixtureOwner     = "solana-sweep-settlement-test"
	solanaSweepFixtureMint      = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
	solanaSweepLamportsPerSig   = int64(5000)
	// The rent-exempt minimum for a 165-byte token account, in lamports. It is a
	// stated constant here because the fixture's node reports it; production
	// asks the cluster, which moves it with the rent parameters.
	solanaSweepFixtureRent = int64(2_039_280)
)

// solanaSweepKey is one ed25519 keypair in the two forms this lane needs: the
// base58 address the ledger stores, and the signer the builder calls.
type solanaSweepKey struct {
	private ed25519.PrivateKey
	address string
}

func newSolanaSweepKey(t *testing.T) *solanaSweepKey {
	t.Helper()
	_, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	address := solana.PrivateKey(private).PublicKey().String()
	// The profile's own gate, applied to the fixture's own keys. A generated
	// pubkey shorter than 35 characters is a 2^-57 event and would otherwise make
	// this test fail somewhere far from here.
	if !SolanaProfile.canonicalStoredAddress(address) {
		t.Fatalf("generated a key whose address %q is not canonical", address)
	}
	return &solanaSweepKey{private: private, address: address}
}

func (k *solanaSweepKey) signer(t *testing.T) *solanaoutbound.KeySigner {
	t.Helper()
	signer, err := solanaoutbound.NewKeySigner(&k.private)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

// solanaSweepFixtureResolver hands back the key for whichever address it is
// asked about — the deposit wallet for the authority, the treasury for the fee
// payer.
//
// Production derives both from the mnemonic; here they are generated, and the
// fixture writes the SAME addresses into wallets, so a resolver that returned
// the wrong key would be caught by the signing boundary rather than quietly
// signing.
type solanaSweepFixtureResolver struct {
	keys map[string]*solanaSweepKey
	// roles records which role each address was asked for, so a test can assert
	// the lane resolved TWO distinct identities rather than one twice.
	roles map[string]SignerRole
}

func (r solanaSweepFixtureResolver) ResolveSolanaSourceSigner(
	_ context.Context, identity SourceSignerIdentity,
) (ResolvedSolanaSourceSigner, error) {
	key, found := r.keys[identity.SourceAddress]
	if !found {
		return ResolvedSolanaSourceSigner{}, ErrSourceSignerMismatch
	}
	r.roles[identity.SourceAddress] = identity.Role
	private := key.private
	signer, err := solanaoutbound.NewKeySigner(&private)
	if err != nil {
		return ResolvedSolanaSourceSigner{}, err
	}
	return NewResolvedSolanaSourceSigner(
		signer, "local://fiatless-test/solana/sweep", "version-1",
	)
}

// stubSolanaNode answers every read the lane makes, and records what it was
// asked. The balances are set per test rather than derived, and the token-account
// rent is what distinguishes "the treasury already has an account" from "one has
// to be created and paid for".
type stubSolanaNode struct {
	reference     string
	lamports      map[string]*big.Int
	splBalance    map[string]*big.Int
	rent          map[string]int64
	window        solanaoutbound.BlockhashWindow
	referenceErr  error
	splBalanceErr error
	rentErr       error
}

func (s *stubSolanaNode) NetworkReference(context.Context) (string, error) {
	if s.referenceErr != nil {
		return "", s.referenceErr
	}
	return s.reference, nil
}

func (s *stubSolanaNode) LamportBalanceAtHead(
	_ context.Context, address string,
) (*big.Int, error) {
	if balance, found := s.lamports[address]; found {
		return new(big.Int).Set(balance), nil
	}
	return new(big.Int), nil
}

func (s *stubSolanaNode) SPLBalanceAtHead(
	_ context.Context, owner, mint string,
) (*big.Int, error) {
	if s.splBalanceErr != nil {
		return nil, s.splBalanceErr
	}
	if balance, found := s.splBalance[owner+"|"+mint]; found {
		return new(big.Int).Set(balance), nil
	}
	return new(big.Int), nil
}

func (s *stubSolanaNode) TokenAccountRentLamports(
	_ context.Context, owner, mint string,
) (int64, error) {
	if s.rentErr != nil {
		return 0, s.rentErr
	}
	return s.rent[owner+"|"+mint], nil
}

func (s *stubSolanaNode) BlockhashWindow(
	context.Context,
) (solanaoutbound.BlockhashWindow, error) {
	return s.window, nil
}

func (s *stubSolanaNode) BlockHeight(context.Context) (uint64, error) {
	return s.window.CurrentHeight, nil
}

var _ SolanaSweepRPC = (*stubSolanaNode)(nil)

// stubSolanaBroadcaster records the exact bytes it was handed and answers as the
// cluster would.
type stubSolanaBroadcaster struct {
	outcome  solanaoutbound.SendOutcome
	err      error
	calls    int
	lastWire []byte
	// signature is what the cluster echoes back. Empty means the
	// "already processed" arm, where the node reports no id.
	signature string
	// echoOwnSignature makes the stub answer with the first signature of the
	// bytes it was given, which is what a healthy cluster does.
	echoOwnSignature bool
}

func (s *stubSolanaBroadcaster) Send(
	_ context.Context, encoded string,
) (solanaoutbound.SendOutcome, string, error) {
	s.calls++
	wire, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return solanaoutbound.SendAmbiguous, "", err
	}
	s.lastWire = wire
	if s.err != nil {
		return solanaoutbound.SendAmbiguous, "", s.err
	}
	if s.echoOwnSignature {
		transaction, decodeErr := solana.TransactionFromBytes(wire)
		if decodeErr != nil || len(transaction.Signatures) == 0 {
			return solanaoutbound.SendAmbiguous, "", decodeErr
		}
		return s.outcome, transaction.Signatures[0].String(), nil
	}
	return s.outcome, s.signature, nil
}

type solanaSweepFixture struct {
	db           *gorm.DB
	store        *Store
	executions   *ExecutionStore
	worker       *SolanaSweepWorker
	node         *stubSolanaNode
	broadcaster  *stubSolanaBroadcaster
	resolver     solanaSweepFixtureResolver
	blockchainID uuid.UUID
	nativeAsset  uuid.UUID
	tokenAsset   uuid.UUID
	sweptAsset   uuid.UUID
	projectID    uuid.UUID
	accountID    uuid.UUID
	sessionID    uuid.UUID
	deposit      *solanaSweepKey
	treasury     *solanaSweepKey
	depositRowID uuid.UUID
	metaID       uuid.UUID
	blockID      uuid.UUID
	policyID     uuid.UUID
	standard     models.AssetStandard
}

func (f solanaSweepFixture) scalar(t *testing.T, query string, args ...any) int64 {
	t.Helper()
	var count int64
	if err := f.db.Raw(query, args...).Scan(&count).Error; err != nil {
		t.Fatalf("count: %v\nquery: %s", err, strings.TrimSpace(query))
	}
	return count
}

func (f solanaSweepFixture) text(t *testing.T, query string, args ...any) string {
	t.Helper()
	var value string
	if err := f.db.Raw(query, args...).Scan(&value).Error; err != nil {
		t.Fatalf("read: %v\nquery: %s", err, strings.TrimSpace(query))
	}
	return value
}

// solanaSweepPolicies covers BOTH consolidatable assets, always.
//
// Not just the one under test. Provisioning marks the native asset sweepable and
// the fixture marks the mint sweepable, so QueueSolanaSweepSessions opens a
// session for each — and ClaimPlanningForNetworks refuses a session whose asset
// has no policy. A one-asset policy set therefore makes which session gets
// planned depend on row order, which is how a passing test turns into a flake
// and then into a lane that consolidates only whichever asset sorted first.
//
// The SPL key is deliberately MIXED CASE: it is
// `solana:Tokenkeg…:<mint>`, and base58 is case significant. A policy layer that
// demanded lowercase — as this one did — refuses it outright, which is what made
// every token consolidation off EIP-155 unconfigurable.
func solanaSweepPolicies(t *testing.T) PolicySet {
	t.Helper()
	entries := make([]AssetPolicy, 0, 2)
	// The minimum is stated at each asset's OWN scale. A policy carrying more
	// precision than the asset supports is refused at session creation with a
	// message about precision — and openSweepSessions treats that as an ordinary
	// "not sweepable right now", so the asset silently never gets a session.
	for assetKey, minimum := range map[string]string{
		"native": "0.000000001",
		SolanaProfile.tokenAssetKey(solanaSweepFixtureMint): "0.000001",
	} {
		entries = append(entries, AssetPolicy{
			Namespace: SolanaProfile.Namespace, Reference: solanaSweepFixtureReference,
			AssetKey: assetKey, MinimumSweepAmount: minimum, RetainAmount: "0",
			// A slot gap, not a block-height one: chain_blocks.position is a SLOT
			// on this chain. The fixture's chain is two slots deep, so any positive
			// value passes; the production default is 150.
			ReferenceMaxBlockGap: 150,
		})
	}
	set, err := NewPolicySet(entries)
	if err != nil {
		t.Fatalf("build the Solana sweep policy set: %v", err)
	}
	return set
}

// newSolanaSweepFixture provisions a canonical Solana cluster with one funded
// deposit wallet and returns a worker wired to it.
//
// The deposit's balance is a REAL chain_effect, never a hardcoded observation
// row: the confirmed-effects sum is the authoritative figure a plan is built
// from, and a fixture that wrote the number directly could not tell a correct
// sum from one that matches nothing and returns zero.
func newSolanaSweepFixture(
	t *testing.T, standard models.AssetStandard, treasuryTokenAccountExists bool,
) *solanaSweepFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	treasury, deposit := newSolanaSweepKey(t), newSolanaSweepKey(t)

	projectID := uuid.MustParse(solanaSweepFixtureProject)
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	nativeAsset := provisioning.DeriveCanonicalAssetID(blockchainID, "native")

	mustExecSweep(t, db, `
		INSERT INTO coins (id, code, name, symbol, is_active)
		VALUES (?, ?, 'Solana', 'SOL', true)`, coinID, "sol-"+suffix)
	mustExecSweep(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Solana', 'SOL', ?, true)`, chainID, "solana-"+suffix, coinID)
	mustExecSweep(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'Solana sweep settlement test', 'SOL', ?)`,
		blockchainID, chainID, string(models.SolanaDevnet))

	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: SolanaProfile.Namespace,
		Reference: solanaSweepFixtureReference,
		// One confirmation: this fixture's chain is two slots deep, and a policy
		// demanding more depth than exists refuses before any address predicate
		// runs.
		NativeDecimals: 9, RequiredConfirmations: 1,
		ProvisioningReason: "solana sweep settlement test", VerificationSource: "test",
		SweepEnabled: true,
	}}, solanaSweepFixtureOwner); err != nil {
		t.Fatalf("provision canonical Solana configuration: %v", err)
	}
	mustExecSweep(t, db, `
		INSERT INTO chain_signer_bindings (
			blockchain_id, signer_profile, derivation_scheme, coin_type,
			main_address, main_derivation_path, activated_at,
			created_by, change_reason, created_at
		) VALUES (?, 'solana-sweep', 'bip44', 501, ?, ?, now(), ?, 'test binding', now())`,
		blockchainID, treasury.address, "m/44'/501'/0'/0/0", solanaSweepFixtureOwner)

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
		checkpointID, blockchainID, SolanaProfile.CheckpointStream,
		blockID, blockHash, blockHash)

	// The SPL asset. It is registered against the same allowlist revision
	// provisioning created, and its identity carries the MINT as
	// contract_address — which is the column the token observation and planning
	// paths read, and which SolanaProfile.tokenAssetKey re-derives and compares.
	tokenAsset := provisioning.DeriveCanonicalAssetID(
		blockchainID, SolanaProfile.tokenAssetKey(solanaSweepFixtureMint))
	mustExecSweep(t, db, `
		INSERT INTO chain_assets (
			id, blockchain_id, coin_id, asset_key, standard, amount_model, decimals,
			identity, registered_revision, created_at, updated_at
		) VALUES (?, ?, ?, ?, 'solana_spl', 'atomic_integer', 6,
			jsonb_build_object('contract_address', ?::text), 1, now(), now())`,
		tokenAsset, blockchainID, coinID,
		SolanaProfile.tokenAssetKey(solanaSweepFixtureMint), solanaSweepFixtureMint)
	mustExecSweep(t, db, `
		INSERT INTO chain_asset_states (
			chain_asset_id, blockchain_id, state, deposit_enabled, withdraw_enabled,
			sweep_enabled, allowlist_revision, verified_position, verified_block_hash,
			created_at, updated_at
		) VALUES (?, ?, 'active', true, true, true, 1, 1, ?, now(), now())`,
		tokenAsset, blockchainID, blockHash)

	sweptAsset := nativeAsset
	if standard != models.AssetStandardNative {
		sweptAsset = tokenAsset
	}

	metaID, treasuryWalletID, depositWalletRowID := uuid.New(), uuid.New(), uuid.New()
	mustExecSweep(t, db, `
		INSERT INTO wallet_meta (id, main_wallet, blockchain_id)
		VALUES (?, ?, ?)`, metaID, treasury.address, blockchainID)
	mustExecSweep(t, db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path,
			created_at, updated_at)
		VALUES (?, ?, ?, 0, ?, now(), now())`,
		treasuryWalletID, treasury.address, metaID, "m/44'/501'/0'/0/0")
	mustExecSweep(t, db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path,
			created_at, updated_at)
		VALUES (?, ?, ?, 1, ?, now(), now())`,
		depositWalletRowID, deposit.address, metaID, "m/44'/501'/0'/0/1")

	accountID := uuid.New()
	mustExecSweep(t, db, `
		INSERT INTO project_asset_accounts (
			id, project_id, blockchain_id, chain_asset_id, status, metadata
		) VALUES (?, ?, ?, ?, 'active', '{"solana_sweep_test":true}'::jsonb)`,
		accountID, projectID, blockchainID, nativeAsset)

	// A starting native balance so the fee hold has something to reserve
	// against. It is an operator adjustment rather than a chain effect because
	// the deposit's own effect below is what the OBSERVATION must find, and
	// giving it a posting too would let a broken observation pass on the wrong
	// row.
	auditID := uuid.New()
	mustExecSweep(t, db, `
		INSERT INTO audit_events (
			id, project_id, actor_type, actor_id, action, target_type, target_id,
			metadata, occurred_at, created_at
		) VALUES (?, ?, 'system', ?, 'solana.balance.seed', 'project_asset_account',
			?, '{}'::jsonb, now(), now())`,
		auditID, projectID, solanaSweepFixtureOwner, accountID.String())
	mustExecSweep(t, db, `
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, project_id, blockchain_id, chain_asset_id,
			direction, amount, raw_amount, role, source_type, audit_event_id,
			created_by, effective_at, created_at
		) VALUES (?, ?, ?, ?, ?, 'credit', 100::numeric, '100', 'adjustment',
			'operator_adjustment', ?, ?, now(), now())`,
		uuid.New(), accountID, projectID, blockchainID, nativeAsset, auditID,
		solanaSweepFixtureOwner)

	depositID := uuid.New()
	mustExecSweep(t, db, `
		INSERT INTO deposit_wallets (
			id, project_id, blockchain_id, wallet_id, external_id,
			requested_address_type, actual_address_type, address, status,
			history_sync_status, history_sync_completed_at, max_attempts,
			next_attempt_at, requested_by, completed_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, 'solana_base58', 'solana_base58', ?,
			'active', 'completed', now() - interval '2 minutes', 10, NULL, ?,
			now() - interval '2 minutes', now() - interval '3 minutes',
			now() - interval '2 minutes')`,
		depositID, projectID, blockchainID, depositWalletRowID,
		"solana-sweep-"+suffix, deposit.address, solanaSweepFixtureOwner)
	mustExecSweep(t, db, `
		INSERT INTO deposit_wallet_requested_assets (
			deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision, created_at
		) VALUES (?, ?, ?, 1, now() - interval '3 minutes')`,
		depositID, blockchainID, sweptAsset)

	fixture := &solanaSweepFixture{
		db: db, blockchainID: blockchainID, nativeAsset: nativeAsset,
		tokenAsset: tokenAsset, sweptAsset: sweptAsset, projectID: projectID,
		accountID: accountID, deposit: deposit, treasury: treasury,
		depositRowID: depositWalletRowID, metaID: metaID, blockID: blockID,
		policyID: policyID, standard: standard,
	}

	// The money, as a real confirmed effect at the reference block.
	if standard == models.AssetStandardNative {
		fixture.creditDeposit(t, nativeAsset, "10")
	} else {
		fixture.creditDeposit(t, tokenAsset, "25")
	}

	policies := solanaSweepPolicies(t)
	store, err := NewStore(db, policies)
	if err != nil {
		t.Fatal(err)
	}
	resolver := solanaSweepFixtureResolver{
		keys: map[string]*solanaSweepKey{
			deposit.address: deposit, treasury.address: treasury,
		},
		roles: map[string]SignerRole{},
	}
	executions, err := NewSolanaExecutionStore(db, policies, resolver)
	if err != nil {
		t.Fatal(err)
	}

	treasuryRent := int64(0)
	if !treasuryTokenAccountExists {
		treasuryRent = solanaSweepFixtureRent
	}
	node := &stubSolanaNode{
		reference: solanaSweepFixtureReference,
		lamports: map[string]*big.Int{
			// Above the confirmed balance, which is the only direction a head read
			// may differ in on this chain: nothing this system does reduces a
			// deposit address's SOL, because the treasury pays every fee.
			deposit.address: big.NewInt(20_000_000_000),
		},
		splBalance: map[string]*big.Int{
			deposit.address + "|" + solanaSweepFixtureMint: big.NewInt(25_000_000),
		},
		rent: map[string]int64{
			treasury.address + "|" + solanaSweepFixtureMint: treasuryRent,
		},
		window: solanaoutbound.BlockhashWindow{
			Blockhash:            solana.MustHashFromBase58(solanaSweepFixtureMint).String(),
			LastValidBlockHeight: 1_000_150,
			CurrentHeight:        1_000_000,
		},
	}
	observation, err := NewSolanaObservationNetwork(
		blockchainID, solanaSweepFixtureReference, "solana-sweep-jsonrpc", node,
	)
	if err != nil {
		t.Fatal(err)
	}
	planning, err := NewSolanaPlanningNetwork(
		blockchainID, solanaSweepFixtureReference, "solana-sweep-jsonrpc", node,
		solanaSweepLamportsPerSig,
	)
	if err != nil {
		t.Fatal(err)
	}
	broadcaster := &stubSolanaBroadcaster{
		outcome: solanaoutbound.SendAccepted, echoOwnSignature: true,
	}
	worker, err := NewSolanaSweepWorker(
		store, executions, observation, planning, broadcaster,
		SolanaSweepWorkerConfig{
			Owner: solanaSweepFixtureOwner, LeaseDuration: 2 * time.Minute,
			PlanningPageSize: 50, NodeTimeout: 20 * time.Second,
			BroadcastTimeout: 15 * time.Second,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	fixture.store, fixture.executions, fixture.worker = store, executions, worker
	fixture.node, fixture.broadcaster, fixture.resolver = node, broadcaster, resolver
	return fixture
}

// creditDeposit posts one confirmed inbound transfer to the deposit address, in
// Solana's exact base58 form — canonical ingestion composes its writer with
// AddressExact, so nothing folds the case on the way in.
func (f *solanaSweepFixture) creditDeposit(
	t *testing.T, assetID uuid.UUID, amount string,
) {
	t.Helper()
	key := uuid.New().String()[:8]
	blockHash := "0x" + strings.Repeat("ab", 32)
	txID, eventID := uuid.New(), uuid.New()
	// A Solana transaction id is a 64-byte signature, so 128 hex characters.
	//
	// The WHOLE key is repeated, not its first two characters. Two characters is
	// 256 distinct hashes, and this helper is called twice against one blockchain
	// by the repeat-sweep test — so uq_chain_transactions_chain_hash rejected the
	// seed roughly one run in 256, as a "duplicate key" failure inside a fixture
	// that looks nothing like the property under test.
	txHash := "0x" + strings.Repeat(key, 16)
	mustExecSweep(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, effective_policy_id, effective_policy_version,
			confirmation_mode, required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, 1, ?, 'confirmed', ?, 1, 'count', 1, 1, 0, 100,
			now(), now(), false, now(), now())`,
		txID, f.blockchainID, txHash, f.blockID, blockHash, f.policyID)
	mustExecSweep(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, event_key,
			tx_id, event_kind, source, status, finality, allowlist_revision,
			event_time, created_at, updated_at, chain_transaction_id
		) VALUES (?, ?, ?, 1, ?, ?, ?, 'transfer', 'node', 'canonical',
			'finalized', 1, now(), now(), now(), ?)`,
		eventID, f.blockchainID, f.blockID, blockHash,
		"solana-credit-"+key, txHash, txID)
	mustExecSweep(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			wallet_id, address, amount, raw_amount, kind, created_at
		) VALUES (?, ?, ?, ?, 0, ?, ?, ?, ?::numeric, ?, 'balance_delta', now())`,
		uuid.New(), f.blockchainID, eventID, "solana-credit-effect-"+key, assetID,
		f.depositRowID, f.deposit.address, amount, amount)
}

// sweepToBroadcast runs the real lane: open the session, enrol the wallet,
// observe and plan and hold the fee, then sign and send. It returns the exact
// signed hash, which is the only handle settlement joins on.
func (f *solanaSweepFixture) sweepToBroadcast(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	f.sweepToReservation(t)
	if got := f.scalar(t, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE blockchain_id = ? AND status = 'active'
	`, f.blockchainID); got != 1 {
		t.Fatalf("reservation did not hold a fee: %d active holds", got)
	}
	if err := f.worker.ProcessNext(ctx); err != nil {
		t.Fatalf("broadcast the Solana consolidation: %v", err)
	}
	hash := f.text(t, `
		SELECT intent.tx_hash
		  FROM evm_sweep_signed_transaction_intents AS intent
		  JOIN evm_sweep_leg_executions AS execution
		    ON execution.id = intent.evm_sweep_leg_execution_id
		 WHERE execution.blockchain_id = ? AND execution.status = 'broadcast'
	`, f.blockchainID)
	// 128 hex characters, not 64: the identity of a Solana transaction is its
	// first SIGNATURE. A 66-character value here would mean the lane wrote an
	// EVM-shaped hash and settlement could never join it.
	if !strings.HasPrefix(hash, "0x") || len(hash) != 130 {
		t.Fatalf("no broadcast Solana consolidation intent: %q", hash)
	}
	return hash
}

// sweepToReservation runs the lane up to the fee hold and stops there, which is
// the state a worker is in the instant before it signs.
//
// # Why the two loops
//
// This cluster has TWO consolidatable assets — native SOL and the mint — so
// QueueSolanaSweepSessions opens two sessions, planning claims one at a time,
// and ReserveNext picks ONE queued item at random from whichever is planned. A
// single call to each would work only when the pick happened to land on the
// asset under test.
//
// Looping is also what production does: these are poll loops, and the lane's
// progress is a property of repetition rather than of one tick. The bounds are
// small and the assertion is on the durable row, so a lane that stopped making
// progress fails here rather than spinning.
func (f *solanaSweepFixture) sweepToReservation(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	if err := f.worker.QueueSolanaSweepSessions(ctx); err != nil {
		t.Fatalf("queue the Solana sweep session: %v", err)
	}
	for attempt := 0; attempt < 4; attempt++ {
		lease, err := f.store.ClaimPlanningForNetworks(
			ctx, "solana-planner", time.Minute, []uuid.UUID{f.blockchainID},
		)
		if err != nil || lease == nil {
			break
		}
		if _, err := f.store.AdvancePlanningPage(ctx, *lease, 50); err != nil {
			t.Fatalf("advance planning: %v", err)
		}
	}
	if got := f.scalar(t, `
		SELECT count(*) FROM evm_sweep_items
		 WHERE blockchain_id = ? AND chain_asset_id = ? AND status = 'queued'
	`, f.blockchainID, f.sweptAsset); got != 1 {
		t.Fatalf("planning enrolled %d items for the asset under test", got)
	}
	for attempt := 0; attempt < 6; attempt++ {
		if err := f.worker.ReserveNext(ctx); err != nil {
			t.Fatalf("reserve the Solana consolidation: %v", err)
		}
		if f.scalar(t, `
			SELECT count(*) FROM evm_sweep_fee_reservations
			 WHERE blockchain_id = ? AND status = 'active'
		`, f.blockchainID) == 1 {
			break
		}
	}
	// The session the reserved item belongs to, read back rather than assumed:
	// with two assets in flight the claim order decides which lease planned it.
	f.sessionID = uuid.MustParse(f.text(t, `
		SELECT session_id::text FROM evm_sweep_items
		 WHERE blockchain_id = ? AND chain_asset_id = ? AND status = 'reserved'
	`, f.blockchainID, f.sweptAsset))
}

// reserveUntilError drives the reservation loop until it reports a failure,
// which is what a refusal-shaped test needs: the loop must be able to reach the
// item under test even when another asset's item is picked first.
func (f *solanaSweepFixture) reserveUntilError(t *testing.T) error {
	t.Helper()
	ctx := context.Background()
	if err := f.worker.QueueSolanaSweepSessions(ctx); err != nil {
		t.Fatalf("queue the Solana sweep session: %v", err)
	}
	for attempt := 0; attempt < 4; attempt++ {
		lease, err := f.store.ClaimPlanningForNetworks(
			ctx, "solana-planner", time.Minute, []uuid.UUID{f.blockchainID},
		)
		if err != nil || lease == nil {
			break
		}
		if _, err := f.store.AdvancePlanningPage(ctx, *lease, 50); err != nil {
			t.Fatalf("advance planning: %v", err)
		}
	}
	var last error
	for attempt := 0; attempt < 6; attempt++ {
		if last = f.worker.ReserveNext(ctx); last != nil {
			return last
		}
	}
	return last
}

// observeOutcome ingests the confirmed transaction the signed intent named, with
// the fee the cluster charges either way.
//
// The SENDER is the TREASURY, and that is the whole point of this fixture's
// settlement half: internal/chainsync/solana records message account zero — the
// FEE PAYER — as sender_address, because a Solana transaction names no sender.
// Writing the deposit address here instead would make the test pass against a
// settlement path that compares the wrong two addresses.
func (f *solanaSweepFixture) observeOutcome(
	t *testing.T, txHash string, feeLamports int64, succeeded bool,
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
	feeDisplay := decimal.NewFromInt(feeLamports).Shift(-9).String()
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
		f.treasury.address, feeDisplay, feeDisplay, f.policyID, version,
		required, required)
	mustExecSweep(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash,
			chain_transaction_id, event_key, tx_id, event_kind, source, status,
			finality, allowlist_revision, event_time, created_at, updated_at
		) VALUES (?, ?, ?, 42, ?, ?, ?, ?, 'solana_transaction_fee', 'node',
			'canonical', 'finalized', 1, now(), now(), now())`,
		eventID, f.blockchainID, blockID, blockHash, txID,
		"solana:"+txHash+":fee", txHash)
	mustExecSweep(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			wallet_id, address, amount, raw_amount, kind, created_at
		) VALUES (?, ?, ?, ?, 0, ?, NULL, ?, (-?::numeric), ?, 'fee', now())`,
		effectID, f.blockchainID, eventID, "payer:"+f.treasury.address,
		f.nativeAsset, f.treasury.address, feeDisplay, "-"+feeDisplay)
	// The posting canonical ingestion writes for that effect. Settlement consumes
	// the hold against THIS row, and refuses to charge anything without it.
	mustExecSweep(t, f.db, `
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, project_id, blockchain_id, chain_asset_id,
			direction, amount, raw_amount, role, source_type, chain_effect_id,
			created_by, effective_at, created_at
		) VALUES (?, ?, ?, ?, ?, 'debit', ?::numeric, ?, 'network_fee',
			'chain_effect', ?, ?, now(), now())`,
		uuid.New(), f.accountID, f.projectID, f.blockchainID, f.nativeAsset,
		feeDisplay, feeDisplay, effectID, solanaSweepFixtureOwner)
}

// TestASolanaConsolidationSweepsTheWholeBalance is the money shape, asserted off
// the BROADCAST BYTES rather than off the code that produced them.
//
// The fee is not subtracted. On EVM and Tron the address that signs is the
// address that pays, so `ceiling = retain + fee + amount` is an accounting
// identity. Here the treasury is the FEE PAYER, named separately by the
// transaction, so the deposit address gives up everything and the fee leaves a
// different account. Getting that backwards would strand exactly `maximum_fee`
// lamports in every deposit address on every sweep, forever.
func TestASolanaConsolidationSweepsTheWholeBalance(t *testing.T) {
	fixture := newSolanaSweepFixture(t, models.AssetStandardNative, true)
	hash := fixture.sweepToBroadcast(t)

	// The plan, read from the row rather than recomputed.
	amount := fixture.text(t, `
		SELECT amount_atomic::text FROM evm_sweep_native_plans
		 WHERE blockchain_id = ?`, fixture.blockchainID)
	if amount != "10000000000" {
		t.Fatalf("the plan sweeps %s lamports, want the whole 10000000000", amount)
	}
	fee := fixture.text(t, `
		SELECT maximum_fee_atomic::text FROM evm_sweep_native_plans
		 WHERE blockchain_id = ?`, fixture.blockchainID)
	if want := "10000"; fee != want {
		t.Fatalf("the fee ceiling is %s lamports, want %s (two signatures)", fee, want)
	}
	if mode := fixture.text(t, `
		SELECT fee_mode FROM evm_sweep_native_plans WHERE blockchain_id = ?
	`, fixture.blockchainID); mode != "solana_lamports" {
		t.Fatalf("the plan was quoted as %q", mode)
	}

	// THE BYTES. Parsed back with solana-go and read for what they actually
	// authorise, because a test that re-derives the amount from the code under
	// test cannot see a doubled or reversed transfer.
	transaction, err := solana.TransactionFromBytes(fixture.broadcaster.lastWire)
	if err != nil {
		t.Fatalf("the broadcast bytes are not a Solana transaction: %v", err)
	}
	if got := len(transaction.Signatures); got != 2 {
		t.Fatalf("the consolidation carries %d signatures, want 2", got)
	}
	if payer := transaction.Message.AccountKeys[0].String(); payer != fixture.treasury.address {
		t.Fatalf("account zero is %s, want the treasury %s", payer, fixture.treasury.address)
	}
	if authority := transaction.Message.AccountKeys[1].String(); authority != fixture.deposit.address {
		t.Fatalf("the authority is %s, want the deposit wallet %s",
			authority, fixture.deposit.address)
	}
	if got := len(transaction.Message.Instructions); got != 1 {
		t.Fatalf("a SOL consolidation carries %d instructions, want 1", got)
	}
	// The system-program transfer's data: a 4-byte little-endian instruction
	// index (2 = Transfer) followed by the u64 lamports.
	data := transaction.Message.Instructions[0].Data
	if len(data) != 12 {
		t.Fatalf("the transfer instruction is %d bytes, want 12", len(data))
	}
	var lamports uint64
	for index := 11; index >= 4; index-- {
		lamports = lamports<<8 | uint64(data[index])
	}
	if lamports != 10_000_000_000 {
		t.Fatalf("the broadcast transfer moves %d lamports, want 10000000000", lamports)
	}
	// And the signed hash is the first signature in this deployment's one
	// spelling.
	if want := "0x" + hex.EncodeToString(transaction.Signatures[0][:]); want != hash {
		t.Fatalf("the persisted hash %s is not the first signature %s", hash, want)
	}

	// Two identities were resolved, and they were the two roles.
	if role := fixture.resolver.roles[fixture.deposit.address]; role != SignerRoleDepositWallet {
		t.Fatalf("the deposit wallet was resolved as %q", role)
	}
	if role := fixture.resolver.roles[fixture.treasury.address]; role != SignerRoleTreasury {
		t.Fatalf("the treasury was resolved as %q", role)
	}

	// The sidecar exists and pins the horizon the bytes cannot carry.
	if got := fixture.scalar(t, `
		SELECT count(*) FROM solana_sweep_transaction_intents
		 WHERE blockchain_id = ? AND transaction_hash = ?
		   AND last_valid_block_height = 1000150 AND fee_payer_address = ?
	`, fixture.blockchainID, hash, fixture.treasury.address); got != 1 {
		t.Fatal("the consolidation pinned no blockhash horizon")
	}
	// And the allocation carries NO nonce: Solana's replay fence is the
	// blockhash, and a nonce here would mean the lane burned a replay slot this
	// signature knows nothing about.
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_nonce_allocations
		 WHERE blockchain_id = ? AND nonce IS NOT NULL
	`, fixture.blockchainID); got != 0 {
		t.Fatal("a Solana consolidation was allocated an account nonce")
	}
}

// TestASolanaConsolidationSettlesAgainstTheFeePayer is the settlement half.
//
// It is the check that would fail silently: canonical ingestion records the FEE
// PAYER as sender_address, so a settlement comparing that against the leg's
// source compares two addresses that are both correct and different. The failure
// arrives as an ordinary conflict — the hold stays active, the item stays
// reserved, and the lane reports no work rather than an error.
func TestASolanaConsolidationSettlesAgainstTheFeePayer(t *testing.T) {
	fixture := newSolanaSweepFixture(t, models.AssetStandardNative, true)
	hash := fixture.sweepToBroadcast(t)
	fixture.observeOutcome(t, hash, 10_000, true)

	result, err := fixture.executions.SettleNextCanonicalSweep(
		context.Background(), solanaSweepFixtureOwner, []uuid.UUID{fixture.blockchainID},
	)
	if err != nil {
		t.Fatalf("settle the Solana consolidation: %v", err)
	}
	if !result.Settled || !result.ItemSettled || result.Failed {
		t.Fatalf("a successful Solana consolidation settled as %+v", result)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_leg_executions
		 WHERE blockchain_id = ? AND status = 'settled'
	`, fixture.blockchainID); got != 1 {
		t.Fatal("the successful leg did not settle")
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE blockchain_id = ? AND status = 'consumed'
		   AND settlement_posting_id IS NOT NULL
	`, fixture.blockchainID); got != 1 {
		t.Fatal("the fee hold did not close against the posting it charged")
	}
}

// TestAFailedSolanaConsolidationSettlesFeeOnly is the other verdict.
//
// A Solana transaction can enter the ledger and fail — an insufficient balance,
// a frozen token account. The fee is charged either way, so the hold must be
// consumed against the exact fee posting AND nothing may be treated as swept:
// the leg is parked for an operator, and the address goes back on the market.
func TestAFailedSolanaConsolidationSettlesFeeOnly(t *testing.T) {
	fixture := newSolanaSweepFixture(t, models.AssetStandardNative, true)
	hash := fixture.sweepToBroadcast(t)
	fixture.observeOutcome(t, hash, 10_000, false)

	result, err := fixture.executions.SettleNextCanonicalSweep(
		context.Background(), solanaSweepFixtureOwner, []uuid.UUID{fixture.blockchainID},
	)
	if err != nil {
		t.Fatalf("settle the failed Solana consolidation: %v", err)
	}
	if !result.Failed {
		t.Fatal("a failed Solana consolidation was not reported as failed")
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_leg_executions
		 WHERE blockchain_id = ? AND status = 'settled'
	`, fixture.blockchainID); got != 0 {
		t.Fatalf("%d failed Solana legs reached 'settled'", got)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_leg_executions
		 WHERE blockchain_id = ? AND status = 'operator_attention'
		   AND attention_reason_code = 'protocol_execution_failed'
		   AND attention_requested_at IS NOT NULL
	`, fixture.blockchainID); got != 1 {
		t.Fatal("the failed leg was not parked with a stated reason")
	}
	// The fee really burned is really charged, and only that.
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
	`, fixture.blockchainID); got != 1 {
		t.Fatal("the hold did not close after a failed consolidation")
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_items
		 WHERE blockchain_id = ? AND status = 'settled'
	`, fixture.blockchainID); got != 1 {
		t.Fatal("the item did not leave the active sweep lane")
	}
}

// TestASolanaAddressConsolidatesTwice is U5's repeat-sweep property on this
// chain.
//
// sweepSessionCandidates requires `completed_at IS NULL`, and the only writer of
// that column is CompleteFinishedSessions — which this lane must call itself. A
// lane that never did would enrol the wallets existing at its first tick and be
// blind to every later deposit forever, while looking correct: the shared
// selector carries the right predicate and has no writer.
func TestASolanaAddressConsolidatesTwice(t *testing.T) {
	fixture := newSolanaSweepFixture(t, models.AssetStandardNative, true)
	ctx := context.Background()
	hash := fixture.sweepToBroadcast(t)
	fixture.observeOutcome(t, hash, 10_000, true)
	if _, err := fixture.executions.SettleNextCanonicalSweep(
		ctx, solanaSweepFixtureOwner, []uuid.UUID{fixture.blockchainID},
	); err != nil {
		t.Fatalf("settle the first Solana consolidation: %v", err)
	}
	first := fixture.sessionID

	// A second deposit arrives at the same address, and the round runs again.
	fixture.creditDeposit(t, fixture.nativeAsset, "7")
	if err := fixture.worker.QueueSolanaSweepSessions(ctx); err != nil {
		t.Fatalf("queue the second Solana round: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_sessions
		 WHERE blockchain_id = ? AND id = ? AND completed_at IS NOT NULL
	`, fixture.blockchainID, first); got != 1 {
		t.Fatal("the finished Solana session never closed its enrolment window")
	}
	// Scoped to the asset under test. The cluster carries two consolidatable
	// assets, so an unscoped count would pass on the OTHER asset's still-open
	// session and prove nothing about repetition.
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_sessions
		 WHERE blockchain_id = ? AND chain_asset_id = ? AND id <> ?
		   AND completed_at IS NULL
	`, fixture.blockchainID, fixture.sweptAsset, first); got != 1 {
		t.Fatal("no second Solana session opened for the same asset")
	}
	for attempt := 0; attempt < 4; attempt++ {
		lease, err := fixture.store.ClaimPlanningForNetworks(
			ctx, "solana-planner-2", time.Minute, []uuid.UUID{fixture.blockchainID},
		)
		if err != nil || lease == nil {
			break
		}
		if _, err := fixture.store.AdvancePlanningPage(ctx, *lease, 50); err != nil {
			t.Fatalf("advance the second planning round: %v", err)
		}
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_items AS item
		  JOIN evm_sweep_sessions AS session ON session.id = item.session_id
		 WHERE item.blockchain_id = ? AND session.id <> ? AND item.status = 'queued'
		   AND item.source_address = ? AND item.chain_asset_id = ?
	`, fixture.blockchainID, first, fixture.deposit.address,
		fixture.sweptAsset); got != 1 {
		t.Fatal("the swept address was not enrolled by the second round")
	}
	// And it consolidates again, for the SECOND deposit only: the first one is
	// already in the treasury, so the confirmed-effects sum now holds 17 SOL.
	if err := fixture.worker.ReserveNext(ctx); err != nil {
		t.Fatalf("reserve the second Solana consolidation: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_native_plans
		 WHERE blockchain_id = ? AND outcome = 'native_transfer'
	`, fixture.blockchainID); got != 2 {
		t.Fatalf("the second round produced %d transfer plans, want 2", got)
	}
}

// TestACrashedSolanaSendIsRecoveredByExactEvidence proves the replay path.
//
// A worker that signed and then died leaves committed evidence and a lease that
// runs out. The retry must hand back the SAME bytes — never a second signature,
// which on this chain would be an independently includable transaction, because
// a fresh blockhash is a fresh transaction and the cluster would accept both.
//
// Nothing here is injected. The lease comes from ClaimPreparation, the evidence
// from PrepareSolanaSignedAttempt, and the second call is the same call the
// restarted replica makes.
func TestACrashedSolanaSendIsRecoveredByExactEvidence(t *testing.T) {
	fixture := newSolanaSweepFixture(t, models.AssetStandardNative, true)
	ctx := context.Background()
	fixture.sweepToReservation(t)

	lease, err := fixture.executions.ClaimPreparation(
		ctx, solanaSweepFixtureOwner, 2*time.Minute, []uuid.UUID{fixture.blockchainID},
	)
	if err != nil || lease == nil {
		t.Fatalf("claim the preparation: lease=%v err=%v", lease, err)
	}
	first, err := fixture.executions.PrepareSolanaSignedAttempt(
		ctx, *lease, fixture.worker.planning,
	)
	if err != nil {
		t.Fatalf("sign the Solana consolidation: %v", err)
	}
	// THE CRASH: the signature and its attempt are committed, nothing recorded a
	// send, and the process died. A restarted replica still holds the lease — the
	// schema will not let it be shortened, reclaimed or re-fenced once evidence
	// exists (protect_evm_sweep_leg_execution), which is precisely the guard that
	// stops a second worker signing a SECOND transaction here — so recovery is
	// this same call again.
	second, err := fixture.executions.PrepareSolanaSignedAttempt(
		ctx, *lease, fixture.worker.planning,
	)
	if err != nil {
		t.Fatalf("replay the crashed Solana consolidation: %v", err)
	}
	if second.TxHash != first.TxHash {
		t.Fatalf("the replay produced hash %s, want the persisted %s",
			second.TxHash, first.TxHash)
	}
	if !bytes.Equal(second.SignedTransactionBytes(), first.SignedTransactionBytes()) {
		t.Fatal("the replay produced different bytes; a second Solana signature is a " +
			"second independently includable transaction, and the cluster would " +
			"accept both")
	}
	if second.SignedTransactionSHA256 != first.SignedTransactionSHA256 {
		t.Fatal("the replay produced a different digest")
	}
	// Exactly one signed intent, one sidecar and one allocation, ever.
	for _, table := range []string{
		"evm_sweep_signed_transaction_intents",
		"solana_sweep_transaction_intents",
		"evm_sweep_nonce_allocations",
	} {
		if got := fixture.scalar(t,
			"SELECT count(*) FROM "+table+" WHERE blockchain_id = ?",
			fixture.blockchainID,
		); got != 1 {
			t.Fatalf("the replay left %d rows in %s", got, table)
		}
	}
	// And the replayed attempt is BROADCASTABLE. The Tron lane once returned one
	// without its nonce-state id or its bytes, so the recovery path was as
	// unbroadcastable as the path it was recovering — and it failed as an
	// "invalid broadcast" rather than as missing evidence.
	if !validInitialBroadcastAttempt(*second) {
		t.Fatal("the replayed attempt cannot be broadcast")
	}
}

// TestSolanaPersistedEvidenceRefusesMutatedBytes is the non-vacuity half of the
// replay above.
//
// The replay path proves nothing if its verifier accepts anything. The intent
// table is immutable, so the mutation is applied to the bytes directly and fed
// to the same function the replay calls.
func TestSolanaPersistedEvidenceRefusesMutatedBytes(t *testing.T) {
	fixture := newSolanaSweepFixture(t, models.AssetStandardNative, true)
	hash := fixture.sweepToBroadcast(t)
	wire := append([]byte(nil), fixture.broadcaster.lastWire...)
	digest := sha256.Sum256(wire)
	identity := map[string]any{
		"from_address":            fixture.deposit.address,
		"fee_payer":               fixture.treasury.address,
		"recent_blockhash":        fixture.node.window.Blockhash,
		"last_valid_block_height": fixture.node.window.LastValidBlockHeight,
	}
	// The unmutated evidence verifies, or the mutations below prove nothing.
	if err := verifyPersistedSolanaSweep(
		wire, hash, digest, identity, fixture.deposit.address,
		fixture.treasury.address, fixture.node.window.Blockhash,
		fixture.node.window.LastValidBlockHeight,
	); err != nil {
		t.Fatalf("the persisted evidence does not verify: %v", err)
	}
	// One flipped byte inside the MESSAGE, leaving the signatures alone: the
	// digest is recomputed, so only the signature check can catch it.
	mutated := append([]byte(nil), wire...)
	mutated[len(mutated)-1] ^= 0x01
	if err := verifyPersistedSolanaSweep(
		mutated, hash, sha256.Sum256(mutated), identity, fixture.deposit.address,
		fixture.treasury.address, fixture.node.window.Blockhash,
		fixture.node.window.LastValidBlockHeight,
	); err == nil {
		t.Fatal("a consolidation whose message was altered after signing verified")
	}
	// A hash that is not the first signature of these bytes.
	if err := verifyPersistedSolanaSweep(
		wire, "0x"+strings.Repeat("ab", 64), digest, identity,
		fixture.deposit.address, fixture.treasury.address,
		fixture.node.window.Blockhash, fixture.node.window.LastValidBlockHeight,
	); err == nil {
		t.Fatal("a foreign hash verified against these bytes")
	}
	// A fee payer that did not sign. This is the Solana-specific one: the
	// treasury is a SEPARATE account from the authority, so a sidecar naming the
	// wrong one would settle against a sender that never paid.
	if err := verifyPersistedSolanaSweep(
		wire, hash, digest, identity, fixture.deposit.address,
		fixture.deposit.address, fixture.node.window.Blockhash,
		fixture.node.window.LastValidBlockHeight,
	); err == nil {
		t.Fatal("a consolidation verified against a fee payer that did not pay")
	}
	// A horizon the sidecar and the identity document disagree about. It is the
	// one fact the bytes cannot carry, so a disagreement here is exactly how an
	// expiry proof would fire against a window the signature does not have.
	if err := verifyPersistedSolanaSweep(
		wire, hash, digest, identity, fixture.deposit.address,
		fixture.treasury.address, fixture.node.window.Blockhash,
		fixture.node.window.LastValidBlockHeight+1,
	); err == nil {
		t.Fatal("a sidecar horizon that disagrees with the signed intent verified")
	}
}

// TestASolanaSPLConsolidationCreatesTheTreasuryTokenAccount covers the SPL path
// with the treasury's associated token account ABSENT.
//
// The rent is real money and a third reservation purpose beside principal and
// fee, so it must be inside the hold — and the instruction that creates the
// account must be in the signed bytes. A plan that quoted no rent would fund the
// account out of a balance nobody held.
func TestASolanaSPLConsolidationCreatesTheTreasuryTokenAccount(t *testing.T) {
	fixture := newSolanaSweepFixture(t, models.AssetStandardSolanaSPL, false)
	hash := fixture.sweepToBroadcast(t)

	fee := fixture.text(t, `
		SELECT maximum_fee_atomic::text FROM evm_sweep_erc20_plan_legs
		 WHERE blockchain_id = ?`, fixture.blockchainID)
	want := decimal.NewFromInt(2*solanaSweepLamportsPerSig + solanaSweepFixtureRent).String()
	if fee != want {
		t.Fatalf("the SPL fee ceiling is %s lamports, want %s (two signatures plus rent)",
			fee, want)
	}
	// ONE leg. A Solana consolidation has no funding transfer, and a second leg
	// would carry an ordering rule nothing could ever satisfy.
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_erc20_plan_legs WHERE blockchain_id = ?
	`, fixture.blockchainID); got != 1 {
		t.Fatalf("the SPL plan has %d legs, want exactly 1", got)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_erc20_plan_legs
		 WHERE blockchain_id = ? AND kind = 'gas_top_up'
	`, fixture.blockchainID); got != 0 {
		t.Fatal("a Solana SPL plan grew a gas top-up leg")
	}

	transaction, err := solana.TransactionFromBytes(fixture.broadcaster.lastWire)
	if err != nil {
		t.Fatalf("the broadcast bytes are not a Solana transaction: %v", err)
	}
	// Two instructions: the idempotent create, then the checked transfer.
	if got := len(transaction.Message.Instructions); got != 2 {
		t.Fatalf("the SPL consolidation carries %d instructions, want 2", got)
	}
	data := transaction.Message.Instructions[1].Data
	if len(data) != solanaoutbound.SPLTransferInstructionDataLength {
		t.Fatalf("the transfer instruction is %d bytes, want %d",
			len(data), solanaoutbound.SPLTransferInstructionDataLength)
	}
	// The AMOUNT and the SCALE, read off the wire. This is the assertion the
	// first attempt at this lane did not have, and it is why a doubled amount and
	// a swapped source/destination both passed its entire suite.
	var amount uint64
	for index := 8; index >= 1; index-- {
		amount = amount<<8 | uint64(data[index])
	}
	if amount != 25_000_000 {
		t.Fatalf("the broadcast SPL transfer moves %d, want 25000000", amount)
	}
	if decimals := data[9]; decimals != 6 {
		t.Fatalf("the transfer commits to %d decimals, want the mint's 6", decimals)
	}
	// And the ACCOUNTS: an SPL instruction names accounts, not owners, so a
	// wrong one sends the right token to the wrong holder while every check on
	// the owner addresses still passes.
	sourceAccount, err := solanaoutbound.AssociatedTokenAccount(
		fixture.deposit.address, solanaSweepFixtureMint)
	if err != nil {
		t.Fatal(err)
	}
	destinationAccount, err := solanaoutbound.AssociatedTokenAccount(
		fixture.treasury.address, solanaSweepFixtureMint)
	if err != nil {
		t.Fatal(err)
	}
	accounts := transaction.Message.Instructions[1].Accounts
	if len(accounts) < 3 {
		t.Fatalf("the transfer names %d accounts, want at least 3", len(accounts))
	}
	if got := transaction.Message.AccountKeys[accounts[0]].String(); got != sourceAccount {
		t.Fatalf("the transfer debits %s, want the deposit's token account %s",
			got, sourceAccount)
	}
	if got := transaction.Message.AccountKeys[accounts[2]].String(); got != destinationAccount {
		t.Fatalf("the transfer credits %s, want the treasury's token account %s",
			got, destinationAccount)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM solana_sweep_transaction_intents
		 WHERE blockchain_id = ? AND transaction_hash = ? AND maximum_fee_lamports = ?
	`, fixture.blockchainID, hash, 2*solanaSweepLamportsPerSig+solanaSweepFixtureRent,
	); got != 1 {
		t.Fatal("the SPL consolidation recorded no ceiling beside its signature")
	}
}

// TestASolanaSPLConsolidationPaysNoRentForAnExistingAccount is the other half of
// the rent decision, and it is what stops the fix above from being "always
// charge rent".
//
// Reporting rent for an account that already exists debits the project for money
// nothing spent, on every consolidation of every mint, forever.
func TestASolanaSPLConsolidationPaysNoRentForAnExistingAccount(t *testing.T) {
	fixture := newSolanaSweepFixture(t, models.AssetStandardSolanaSPL, true)
	fixture.sweepToBroadcast(t)

	fee := fixture.text(t, `
		SELECT maximum_fee_atomic::text FROM evm_sweep_erc20_plan_legs
		 WHERE blockchain_id = ?`, fixture.blockchainID)
	if want := decimal.NewFromInt(2 * solanaSweepLamportsPerSig).String(); fee != want {
		t.Fatalf("the SPL fee ceiling is %s lamports, want %s (two signatures, no rent)",
			fee, want)
	}
}

// TestASolanaConsolidationRefusesAnUnusableTokenAccount proves the refusal is
// reachable through the lane rather than only through the node adapter.
//
// A frozen, foreign-mint or Token-2022 source account reaches the lane as an
// error from the balance read, and the lane must NOT treat that as an empty
// wallet — which is what a flattened "no balance" would look like, and would
// mark the item skipped forever.
func TestASolanaConsolidationRefusesAnUnusableTokenAccount(t *testing.T) {
	fixture := newSolanaSweepFixture(t, models.AssetStandardSolanaSPL, true)
	fixture.node.splBalanceErr = solanaoutbound.ErrDestinationAccountUnusable

	err := fixture.reserveUntilError(t)
	if !errors.Is(err, solanaoutbound.ErrDestinationAccountUnusable) {
		t.Fatalf("an unusable token account was reported as %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_fee_reservations WHERE blockchain_id = ?
	`, fixture.blockchainID); got != 0 {
		t.Fatal("a fee was held against an unusable token account")
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_items
		 WHERE blockchain_id = ? AND status = 'skipped'
	`, fixture.blockchainID); got != 0 {
		t.Fatal("an unusable token account was durably skipped as if it were empty")
	}
}

// TestTheSolanaLaneRefusesAWrongCluster proves the identity check fires before
// any money decision, and that it is the CAIP-2 reference rather than a chain
// id — Solana has none.
func TestTheSolanaLaneRefusesAWrongCluster(t *testing.T) {
	fixture := newSolanaSweepFixture(t, models.AssetStandardNative, true)
	// A different cluster's genesis prefix: well-formed, and not ours.
	fixture.node.reference = "5eykt4UsFv8P8NJdTREpY1vzqKqZKvdpKuc147dw2N9d"[:32]

	if err := fixture.reserveUntilError(t); !errors.Is(err, ErrSolanaObservationNode) {
		t.Fatalf("a foreign cluster was accepted: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_balance_observations WHERE blockchain_id = ?
	`, fixture.blockchainID); got != 0 {
		t.Fatal("a balance observation was written against a foreign cluster")
	}
}

// TestASolanaConsolidationRefusesAClusterEcho proves the broadcast cross-check.
//
// The cluster answers in base58 and this deployment stores one spelling. A node
// that accepted DIFFERENT bytes than the ones we hold is a node whose answer we
// cannot settle against, so the send is treated as ambiguous rather than
// recorded as a success under our own hash.
func TestASolanaConsolidationRefusesAClusterEcho(t *testing.T) {
	fixture := newSolanaSweepFixture(t, models.AssetStandardNative, true)
	fixture.broadcaster.echoOwnSignature = false
	fixture.broadcaster.signature = solana.Signature{1, 2, 3}.String()

	ctx := context.Background()
	fixture.sweepToReservation(t)
	// The send is NOT reported as a success. BroadcastInitial records the
	// mismatch as ambiguous and surfaces a reconciliation error, which is the
	// only safe reading: a node that accepted different bytes than the ones this
	// lane holds is a node whose answer cannot be settled against.
	if err := fixture.worker.ProcessNext(ctx); err == nil {
		t.Fatal("a mismatched cluster echo was reported as a clean send")
	}
	// Ambiguous, not accepted: the attempt records no provider reference.
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_broadcast_attempts
		 WHERE blockchain_id = ? AND status = 'accepted'
	`, fixture.blockchainID); got != 0 {
		t.Fatal("a mismatched cluster echo was recorded as an accepted send")
	}
}

// TestTheSolanaFeePolicyDigestFollowsItsInputs proves the digest is derived and
// not decorative.
//
// A hand-set digest would stay constant while the base fee changed underneath
// it, and plans quoted under both rules would claim to share a policy.
func TestTheSolanaFeePolicyDigestFollowsItsInputs(t *testing.T) {
	if SolanaFeePolicyDigest(5000) == SolanaFeePolicyDigest(6000) {
		t.Fatal("two different base fees hash to one policy digest")
	}
	if !strings.Contains(
		solanaFeePolicyDigestInput(5000, solanaConsolidationSignatures), "signatures=2",
	) {
		t.Fatal("the digest input does not carry the signature count")
	}
	// And the ceiling itself: two signatures, plus rent when there is any.
	fee, err := solanaMaximumFeeLamports(SolanaFeeRequirement{LamportsPerSignature: 5000})
	if err != nil || fee != 10_000 {
		t.Fatalf("a two-signature consolidation costs %d lamports (%v), want 10000", fee, err)
	}
	fee, err = solanaMaximumFeeLamports(SolanaFeeRequirement{
		LamportsPerSignature: 5000, AccountRentLamports: solanaSweepFixtureRent,
	})
	if err != nil || fee != 10_000+solanaSweepFixtureRent {
		t.Fatalf("a consolidation that creates an account costs %d lamports (%v)", fee, err)
	}
	if _, err := solanaMaximumFeeLamports(SolanaFeeRequirement{}); err == nil {
		t.Fatal("a zero base fee quoted a consolidation as costing nothing")
	}
}

var _ = solanarpc.CommitmentFinalized

// TestATokenSweepPolicyIsConstructibleOffEIP155 is the regression for the rule
// that made every non-EVM token consolidation unconfigurable.
//
// AssetPolicy.validate required a lowercase asset key. That is right for
// `native`, for `trx` and for an EVM key, and wrong for every token key off
// EIP-155: both embed base58, where case is significant, and the SPL prefix is
// mixed-case in its own right. The failure was at PolicySet construction — at
// process start — naming "asset key" rather than the chain, so a deployment
// configured for SPL or TRC-20 consolidation simply refused to boot.
func TestATokenSweepPolicyIsConstructibleOffEIP155(t *testing.T) {
	for name, policy := range map[string]AssetPolicy{
		"an SPL mint": {
			Namespace: SolanaProfile.Namespace, Reference: solanaSweepFixtureReference,
			AssetKey:           SolanaProfile.tokenAssetKey(solanaSweepFixtureMint),
			MinimumSweepAmount: "0.000001", RetainAmount: "0",
		},
		"a TRC-20 contract": {
			Namespace: TronProfile.Namespace, Reference: "0x2b6653dc",
			AssetKey:           TronProfile.tokenAssetKey("TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"),
			MinimumSweepAmount: "0.000001", RetainAmount: "0",
		},
		"an ERC-20 contract": {
			Namespace: EIP155Profile.Namespace, ChainID: 1,
			AssetKey:           EIP155Profile.tokenAssetKey("0xab5801a7d398351b8be11c439e05c5b3259aec9b"),
			MinimumSweepAmount: "0.000001", RetainAmount: "0",
		},
		"a native asset": {
			Namespace: SolanaProfile.Namespace, Reference: solanaSweepFixtureReference,
			AssetKey: "native", MinimumSweepAmount: "0.000000001", RetainAmount: "0",
		},
	} {
		if _, err := NewPolicySet([]AssetPolicy{policy}); err != nil {
			t.Errorf("%s is not a configurable sweep policy: %v", name, err)
		}
	}

	// And the fix is not "accept anything". Each of these is still refused, which
	// is what stops the repair from turning a startup failure into a lane that
	// matches no asset and consolidates nothing.
	for name, policy := range map[string]AssetPolicy{
		"an uppercase Tron alias": {
			Namespace: TronProfile.Namespace, Reference: "0x2b6653dc",
			AssetKey: "TRX", MinimumSweepAmount: "1", RetainAmount: "0",
		},
		"a checksummed EVM contract key": {
			Namespace: EIP155Profile.Namespace, ChainID: 1,
			AssetKey:           "evm:erc20:0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B",
			MinimumSweepAmount: "1", RetainAmount: "0",
		},
		"an SPL key naming the incinerator": {
			Namespace: SolanaProfile.Namespace, Reference: solanaSweepFixtureReference,
			AssetKey:           SolanaProfile.TokenAssetKeyPrefix + SolanaProfile.BurnAddress,
			MinimumSweepAmount: "1", RetainAmount: "0",
		},
		"an SPL key with no mint": {
			Namespace: SolanaProfile.Namespace, Reference: solanaSweepFixtureReference,
			AssetKey:           SolanaProfile.TokenAssetKeyPrefix,
			MinimumSweepAmount: "1", RetainAmount: "0",
		},
	} {
		if _, err := NewPolicySet([]AssetPolicy{policy}); err == nil {
			t.Errorf("%s was accepted as a sweep policy", name)
		}
	}
}

// TestTheSolanaSweepWorkerRefusesAnIncoherentComposition covers the guards that
// only fire at startup, where a mistake is cheap to fix and silent to run with.
func TestTheSolanaSweepWorkerRefusesAnIncoherentComposition(t *testing.T) {
	store, executions := validationOnlyStores(t)
	solanaExecutions := &ExecutionStore{
		db: executions.db, solanaResolver: solanaSweepFixtureResolver{
			keys: map[string]*solanaSweepKey{}, roles: map[string]SignerRole{},
		},
	}
	node := &stubSolanaNode{reference: solanaSweepFixtureReference}
	config := SolanaSweepWorkerConfig{
		Owner: "solana-sweep-test", LeaseDuration: 2 * time.Minute,
		PlanningPageSize: 100, NodeTimeout: 20 * time.Second,
		BroadcastTimeout: 45 * time.Second,
	}
	left, right := uuid.New(), uuid.New()
	observation, err := NewSolanaObservationNetwork(
		left, solanaSweepFixtureReference, "solana-sweep-jsonrpc", node,
	)
	if err != nil {
		t.Fatal(err)
	}
	planning, err := NewSolanaPlanningNetwork(
		right, solanaSweepFixtureReference, "solana-sweep-jsonrpc", node,
		solanaSweepLamportsPerSig,
	)
	if err != nil {
		t.Fatal(err)
	}
	broadcaster := &stubSolanaBroadcaster{outcome: solanaoutbound.SendAccepted}
	// Two different clusters composed into one worker: it would observe one and
	// quote the other, and pin that price into an immutable plan.
	if _, err := NewSolanaSweepWorker(
		store, solanaExecutions, observation, planning, broadcaster, config,
	); !errors.Is(err, ErrInvalidSolanaSweepWorker) {
		t.Fatalf("two clusters were composed into one worker: %v", err)
	}

	matched, err := NewSolanaPlanningNetwork(
		left, solanaSweepFixtureReference, "solana-sweep-jsonrpc", node,
		solanaSweepLamportsPerSig,
	)
	if err != nil {
		t.Fatal(err)
	}
	// An execution store built for ANOTHER family. It would take leases here and
	// refuse every signature — a lane that runs its whole schedule and
	// consolidates nothing, which is the exact failure this project keeps
	// finding.
	if _, err := NewSolanaSweepWorker(
		store, executions, observation, matched, broadcaster, config,
	); !errors.Is(err, ErrInvalidSolanaSweepWorker) {
		t.Fatalf("a foreign execution store was composed into the Solana lane: %v", err)
	}
	// And the coherent composition is accepted, or the two refusals above would
	// pass on a constructor that refuses everything.
	worker, err := NewSolanaSweepWorker(
		store, solanaExecutions, observation, matched, broadcaster, config,
	)
	if err != nil {
		t.Fatalf("a coherent Solana lane was refused: %v", err)
	}
	// Six loops, and the names the coverage check reads are derived from them.
	names := worker.TaskNames(SolanaSweepTaskConfig{})
	if len(names) != 6 {
		t.Fatalf("the Solana lane schedules %d loops: %v", len(names), names)
	}
	for _, name := range names {
		if !strings.HasPrefix(name, "canonical-solana-sweep-") {
			t.Fatalf("a Solana consolidation loop is named %q", name)
		}
	}
}

// TestASolanaFeeCeilingRefusesAnUnusableBaseFee proves the fee model fails
// closed rather than quoting a consolidation as free.
func TestASolanaFeeCeilingRefusesAnUnusableBaseFee(t *testing.T) {
	for name, requirement := range map[string]SolanaFeeRequirement{
		"a zero base fee":     {LamportsPerSignature: 0},
		"a negative base fee": {LamportsPerSignature: -1},
		"an absurd base fee": {
			LamportsPerSignature: solanaMaxLamportsPerSignature + 1,
		},
		"negative rent": {LamportsPerSignature: 5000, AccountRentLamports: -1},
	} {
		if _, err := solanaMaximumFeeLamports(requirement); err == nil {
			t.Errorf("%s produced a usable Solana fee ceiling", name)
		}
	}
	// And a network cannot be composed around one, so the refusal lands at
	// startup rather than per item after each has spent a node round trip.
	if _, err := NewSolanaPlanningNetwork(
		uuid.New(), solanaSweepFixtureReference, "solana-sweep-jsonrpc",
		&stubSolanaNode{}, 0,
	); err == nil {
		t.Fatal("a planning network was composed with no base fee")
	}
}
