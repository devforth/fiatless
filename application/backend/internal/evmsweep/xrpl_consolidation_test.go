package evmsweep

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"strconv"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
	"fiatless/internal/xrploutbound"
	xrplwallet "fiatless/pkg/blockchains/xrpl/wallet"

	binarycodec "github.com/Peersyst/xrpl-go/binary-codec"
	"github.com/btcsuite/btcd/btcutil/v2/hdkeychain"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// This file drives a real XRP consolidation, end to end and against Postgres,
// from a chain effect through observation, planning, the fee hold, a real
// signature and a submit — and then proves the reserve rule from both sides, the
// crash recovery from the persisted bytes, and that the same deposit account is
// swept TWICE.
//
// Nothing here injects a worker, a plan, a signer or a prepared attempt. Every
// step goes through the same store methods the composed lane calls, because a
// test that hands the lane its own evidence proves nothing about whether the
// lane can reach that evidence.

const (
	xrplSweepFixtureProject = "00000000-0000-0000-0000-000000000001"
	// The CAIP-2 reference for Testnet. XRPL's references are ORDINALS, not
	// chain ids and not genesis hashes — server_info reports the same number as
	// network_id, which is what the identity check compares against.
	xrplSweepFixtureReference = "1"
	xrplSweepFixtureOwner     = "xrpl-sweep-reserve-test"
	xrplSweepFixtureProvider  = "xrpl-sweep-jsonrpc"

	// Every number below is DISTINCT from every other and from every sum and
	// difference of the others. Twice in this project a test passed against
	// deliberately broken code because a fixture made the right and the wrong
	// answer equal — a node balance that equals the confirmed balance cannot
	// tell `min(confirmed, node)` from either input on its own.
	xrplSweepConfirmedDrops = int64(100_000_000) // what our own ledger confirmed
	xrplSweepNodeDrops      = int64(100_500_000) // what the node reports: HIGHER
	xrplSweepReserveBase    = int64(1_000_000)
	xrplSweepReserveIncr    = int64(200_000)
	xrplSweepOwnerCount     = int64(2)
	// 1_000_000 + 2 * 200_000
	xrplSweepReserveDrops = int64(1_400_000)
	// The deployment's policy retain, on top of the reserve: 0.5 XRP.
	xrplSweepPolicyRetainDrops = int64(500_000)
	xrplSweepRetainDrops       = xrplSweepReserveDrops + xrplSweepPolicyRetainDrops
	xrplSweepFeeDrops          = int64(20)
	// ceiling(100_000_000) - retain(1_900_000) - fee(20)
	xrplSweepAmountDrops = xrplSweepConfirmedDrops - xrplSweepRetainDrops - xrplSweepFeeDrops

	xrplSweepValidatedLedger = uint32(4_200_000)
	xrplSweepAccountSequence = uint32(77)
	// The window the lane signs: validated head plus xrplSweepLedgerWindow.
	xrplSweepLastLedger = int64(4_200_020)
	// What the node reports for the SECOND round, after the first consolidation
	// landed and a 40 XRP deposit arrived. It stays above the confirmed sum of
	// 41_900_020 for the same reason the first one does.
	xrplSweepSecondNodeDrops = int64(42_000_000)
)

// xrplSweepKey is one real XRPL keypair in the two forms this lane needs: the
// classic address the ledger stores, and the signer the SDK signs with.
//
// It is DERIVED rather than hardcoded because this fixture signs. A base58check
// address has a checksum, so a random string matching the shape regex is an
// address no key can ever hold — and a test that used one could reach the
// signing boundary and never get past it.
type xrplSweepKey struct {
	signer  *xrploutbound.KeySigner
	address string
}

func newXRPLSweepKey(t *testing.T) *xrplSweepKey {
	t.Helper()
	seed := make([]byte, 32)
	if _, err := rand.Read(seed); err != nil {
		t.Fatal(err)
	}
	master, err := hdkeychain.NewMaster(seed, &chaincfg.MainNetParams)
	if err != nil {
		t.Fatal(err)
	}
	// The SAME construction production uses: pkg/blockchains/xrpl/wallet builds
	// the SDK wallet from a BIP-32 key, so this fixture's keys are the shape the
	// wallet manager derives rather than a second scheme that happens to work.
	signer, err := xrploutbound.NewKeySigner(xrplwallet.FromBip32Key(master))
	if err != nil {
		t.Fatal(err)
	}
	// The profile's own gate, applied to the fixture's own key. A derived address
	// that is not canonical would otherwise fail somewhere far from here.
	if !XRPLProfile.canonicalStoredAddress(signer.Address()) {
		t.Fatalf("derived a key whose address %q is not canonical", signer.Address())
	}
	return &xrplSweepKey{signer: signer, address: signer.Address()}
}

// xrplSweepFixtureResolver hands back the key for the deposit account.
//
// It is asked for ONE identity per consolidation, unlike Solana's: an XRPL
// Payment names one account, which signs it and burns its fee. The roles map
// records what it was asked for, so a test can assert the lane resolved the
// deposit wallet rather than the treasury.
type xrplSweepFixtureResolver struct {
	keys  map[string]*xrplSweepKey
	roles map[string]SignerRole
}

func (r xrplSweepFixtureResolver) ResolveXRPLSourceSigner(
	_ context.Context, identity SourceSignerIdentity,
) (ResolvedXRPLSourceSigner, error) {
	key, found := r.keys[identity.SourceAddress]
	if !found {
		return ResolvedXRPLSourceSigner{}, ErrSourceSignerMismatch
	}
	r.roles[identity.SourceAddress] = identity.Role
	return NewResolvedXRPLSourceSigner(
		key.signer, "local://fiatless-test/xrpl/sweep", "version-1",
	)
}

// stubXRPLNode answers every read the lane makes and records what it was asked.
type stubXRPLNode struct {
	reference    string
	reading      XRPLAccountReading
	referenceErr error
	readingErr   error
	askedFor     []string
}

func (s *stubXRPLNode) NetworkReference(context.Context) (string, error) {
	if s.referenceErr != nil {
		return "", s.referenceErr
	}
	return s.reference, nil
}

func (s *stubXRPLNode) AccountAtValidatedLedger(
	_ context.Context, address string,
) (XRPLAccountReading, error) {
	s.askedFor = append(s.askedFor, address)
	if s.readingErr != nil {
		return XRPLAccountReading{}, s.readingErr
	}
	return s.reading, nil
}

var _ XRPLSweepRPC = (*stubXRPLNode)(nil)

// stubXRPLBroadcaster records the exact bytes it was handed and answers as the
// network would.
type stubXRPLBroadcaster struct {
	outcome  xrploutbound.SendOutcome
	err      error
	calls    int
	lastBlob string
	// reported is what the node echoes back. Empty means the arm where a node
	// accepted without repeating the id.
	reported string
	// echoOwnHash makes the stub answer with the hash of the bytes it was given,
	// in rippled's own UPPERCASE BARE form, which is what a healthy node does and
	// what NormalizeHash exists to translate.
	echoOwnHash bool
}

func (s *stubXRPLBroadcaster) Submit(
	_ context.Context, blob string,
) (xrploutbound.SendOutcome, string, error) {
	s.calls++
	s.lastBlob = blob
	if s.err != nil {
		return xrploutbound.SendAmbiguous, "", s.err
	}
	if s.echoOwnHash {
		raw, err := hex.DecodeString(blob)
		if err != nil {
			return xrploutbound.SendAmbiguous, "", err
		}
		hash, err := xrploutbound.HashSignedBlob(raw)
		if err != nil {
			return xrploutbound.SendAmbiguous, "", err
		}
		return s.outcome, strings.ToUpper(strings.TrimPrefix(hash, "0x")), nil
	}
	return s.outcome, s.reported, nil
}

var _ XRPLSweepBroadcaster = (*stubXRPLBroadcaster)(nil)

type xrplSweepFixture struct {
	db            *gorm.DB
	store         *Store
	executions    *ExecutionStore
	worker        *XRPLSweepWorker
	node          *stubXRPLNode
	broadcaster   *stubXRPLBroadcaster
	resolver      xrplSweepFixtureResolver
	observation   XRPLObservationNetwork
	planning      XRPLPlanningNetwork
	blockchainID  uuid.UUID
	nativeAsset   uuid.UUID
	projectID     uuid.UUID
	accountID     uuid.UUID
	depositRowID  uuid.UUID
	blockID       uuid.UUID
	blockPosition int64
	policyID      uuid.UUID
	itemID        uuid.UUID
	sessionID     uuid.UUID
	deposit       *xrplSweepKey
	treasury      *xrplSweepKey
}

func (f xrplSweepFixture) scalar(t *testing.T, query string, args ...any) int64 {
	t.Helper()
	var value int64
	if err := f.db.Raw(query, args...).Scan(&value).Error; err != nil {
		t.Fatalf("count: %v\nquery: %s", err, strings.TrimSpace(query))
	}
	return value
}

func (f xrplSweepFixture) text(t *testing.T, query string, args ...any) string {
	t.Helper()
	var value string
	if err := f.db.Raw(query, args...).Scan(&value).Error; err != nil {
		t.Fatalf("read: %v\nquery: %s", err, strings.TrimSpace(query))
	}
	return value
}

// xrplSweepPolicies is the deployment policy for the one asset XRPL can
// consolidate.
//
// XRP only. An issued currency is amount_model 'xrpl_decimal' with NULL
// decimals (migration 92), and every selector in this package requires
// 'atomic_integer' with bounded decimals — so an issued asset cannot become a
// sweep item at all and sweepableStandards refuses the standard by omission.
func xrplSweepPolicies(t *testing.T) PolicySet {
	t.Helper()
	set, err := NewPolicySet([]AssetPolicy{{
		Namespace: XRPLProfile.Namespace, Reference: xrplSweepFixtureReference,
		AssetKey: "native",
		// One drop, stated at XRP's own scale of 6. A policy carrying more
		// precision than the asset supports is refused at session creation with a
		// message about precision — and openSweepSessions treats that as an
		// ordinary "not sweepable right now", so the asset silently never gets a
		// session.
		MinimumSweepAmount: "0.000001",
		// 0.5 XRP, so the plan's retain is provably the SUM of the policy and the
		// reserve rather than either one alone.
		RetainAmount:         "0.5",
		ReferenceMaxBlockGap: 30,
	}})
	if err != nil {
		t.Fatalf("build the XRPL sweep policy set: %v", err)
	}
	return set
}

// newXRPLSweepFixture provisions a canonical XRPL network with one funded
// deposit account and returns a worker wired to it.
//
// The deposit's balance is a REAL chain_effect, never a hardcoded observation
// row: the confirmed-effects sum is the authoritative figure a plan is built
// from, and a fixture that wrote the number directly could not tell a correct
// sum from one that matches nothing and returns zero.
func newXRPLSweepFixture(t *testing.T) *xrplSweepFixture {
	t.Helper()
	return newXRPLSweepFixtureWithPolicies(t, xrplSweepPolicies(t))
}

// newXRPLSweepFixtureWithPolicies is the same fixture under a caller-supplied
// policy set. It exists so a guard test can shorten the freshness windows the
// reservation checks against without moving the numbers every other XRPL test
// measures.
func newXRPLSweepFixtureWithPolicies(t *testing.T, policies PolicySet) *xrplSweepFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	treasury, deposit := newXRPLSweepKey(t), newXRPLSweepKey(t)

	projectID := uuid.MustParse(xrplSweepFixtureProject)
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	nativeAsset := provisioning.DeriveCanonicalAssetID(blockchainID, "native")

	mustExecSweep(t, db, `
		INSERT INTO coins (id, code, name, symbol, is_active)
		VALUES (?, ?, 'XRP', 'XRP', true)`, coinID, "xrp-"+suffix)
	mustExecSweep(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'XRPL', 'XRP', ?, true)`, chainID, "xrpl-"+suffix, coinID)
	mustExecSweep(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'XRPL sweep reserve test', 'XRP', ?)`,
		blockchainID, chainID, string(models.XRPLTestnet))

	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: XRPLProfile.Namespace,
		Reference: xrplSweepFixtureReference,
		// XRP's scale is 6: one XRP is 1_000_000 drops, and drops are the atomic
		// unit every number in this test is stated in.
		NativeDecimals: 6, RequiredConfirmations: 1,
		ProvisioningReason: "xrpl sweep reserve test", VerificationSource: "test",
		SweepEnabled: true,
	}}, xrplSweepFixtureOwner); err != nil {
		t.Fatalf("provision canonical XRPL configuration: %v", err)
	}
	mustExecSweep(t, db, `
		INSERT INTO chain_signer_bindings (
			blockchain_id, signer_profile, derivation_scheme, coin_type,
			main_address, main_derivation_path, activated_at,
			created_by, change_reason, created_at
		) VALUES (?, 'xrpl-sweep', 'bip44', 144, ?, ?, now(), ?, 'test binding', now())`,
		blockchainID, treasury.address, "m/44'/144'/0'/0/0", xrplSweepFixtureOwner)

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
	mustExecSweep(t, db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, allowlist_revision, version, next_position,
			last_block_id, last_block_hash, observed_position, observed_hash,
			node_heads_observed_at, last_successful_scan_at, scanner_stale,
			scanner_lag, created_at, updated_at
		) VALUES (?, ?, ?, 1, 1, 2, ?, ?, 1, ?, now(), now(), false, 0, now(), now())`,
		checkpointID, blockchainID, XRPLProfile.CheckpointStream,
		blockID, blockHash, blockHash)

	metaID, treasuryWalletID, depositWalletRowID := uuid.New(), uuid.New(), uuid.New()
	mustExecSweep(t, db, `
		INSERT INTO wallet_meta (id, main_wallet, blockchain_id)
		VALUES (?, ?, ?)`, metaID, treasury.address, blockchainID)
	mustExecSweep(t, db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path,
			created_at, updated_at)
		VALUES (?, ?, ?, 0, ?, now(), now())`,
		treasuryWalletID, treasury.address, metaID, "m/44'/144'/0'/0/0")
	mustExecSweep(t, db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path,
			created_at, updated_at)
		VALUES (?, ?, ?, 1, ?, now(), now())`,
		depositWalletRowID, deposit.address, metaID, "m/44'/144'/0'/0/1")

	accountID := uuid.New()
	mustExecSweep(t, db, `
		INSERT INTO project_asset_accounts (
			id, project_id, blockchain_id, chain_asset_id, status, metadata
		) VALUES (?, ?, ?, ?, 'active', '{"xrpl_sweep_test":true}'::jsonb)`,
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
		) VALUES (?, ?, 'system', ?, 'xrpl.balance.seed', 'project_asset_account',
			?, '{}'::jsonb, now(), now())`,
		auditID, projectID, xrplSweepFixtureOwner, accountID.String())
	mustExecSweep(t, db, `
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, project_id, blockchain_id, chain_asset_id,
			direction, amount, raw_amount, role, source_type, audit_event_id,
			created_by, effective_at, created_at
		) VALUES (?, ?, ?, ?, ?, 'credit', 1000::numeric, '1000', 'adjustment',
			'operator_adjustment', ?, ?, now(), now())`,
		uuid.New(), accountID, projectID, blockchainID, nativeAsset, auditID,
		xrplSweepFixtureOwner)

	depositID := uuid.New()
	mustExecSweep(t, db, `
		INSERT INTO deposit_wallets (
			id, project_id, blockchain_id, wallet_id, external_id,
			requested_address_type, actual_address_type, address, status,
			history_sync_status, history_sync_completed_at, max_attempts,
			next_attempt_at, requested_by, completed_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, 'xrpl_classic', 'xrpl_classic', ?,
			'active', 'completed', now() - interval '2 minutes', 10, NULL, ?,
			now() - interval '2 minutes', now() - interval '3 minutes',
			now() - interval '2 minutes')`,
		depositID, projectID, blockchainID, depositWalletRowID,
		"xrpl-sweep-"+suffix, deposit.address, xrplSweepFixtureOwner)
	mustExecSweep(t, db, `
		INSERT INTO deposit_wallet_requested_assets (
			deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision, created_at
		) VALUES (?, ?, ?, 1, now() - interval '3 minutes')`,
		depositID, blockchainID, nativeAsset)

	fixture := &xrplSweepFixture{
		db: db, blockchainID: blockchainID, nativeAsset: nativeAsset,
		projectID: projectID, accountID: accountID,
		depositRowID: depositWalletRowID, blockID: blockID, blockPosition: 1,
		policyID: head.PolicyID, deposit: deposit, treasury: treasury,
	}
	// The money, as a real confirmed effect at the reference ledger. 100 XRP in
	// display units is 100_000_000 drops, which is what the confirmed-effects sum
	// projects to.
	fixture.creditDeposit(t, nativeAsset, "100")

	store, err := NewStore(db, policies)
	if err != nil {
		t.Fatal(err)
	}
	resolver := xrplSweepFixtureResolver{
		keys:  map[string]*xrplSweepKey{deposit.address: deposit, treasury.address: treasury},
		roles: map[string]SignerRole{},
	}
	executions, err := NewXRPLExecutionStore(db, policies, resolver)
	if err != nil {
		t.Fatal(err)
	}
	node := &stubXRPLNode{
		reference: xrplSweepFixtureReference,
		reading: XRPLAccountReading{
			Sequence:              xrplSweepAccountSequence,
			ValidatedLedger:       xrplSweepValidatedLedger,
			BalanceDrops:          xrplSweepNodeDrops,
			OwnerCount:            xrplSweepOwnerCount,
			ReserveBaseDrops:      xrplSweepReserveBase,
			ReserveIncrementDrops: xrplSweepReserveIncr,
		},
	}
	observation, err := NewXRPLObservationNetwork(
		blockchainID, xrplSweepFixtureReference, xrplSweepFixtureProvider, node,
	)
	if err != nil {
		t.Fatal(err)
	}
	planning, err := NewXRPLPlanningNetwork(
		blockchainID, xrplSweepFixtureReference, xrplSweepFixtureProvider, node,
		xrplSweepFeeDrops,
	)
	if err != nil {
		t.Fatal(err)
	}
	broadcaster := &stubXRPLBroadcaster{
		outcome: xrploutbound.SendAccepted, echoOwnHash: true,
	}
	worker, err := NewXRPLSweepWorker(
		store, executions, observation, planning, broadcaster,
		XRPLSweepWorkerConfig{
			Owner: xrplSweepFixtureOwner, LeaseDuration: 2 * time.Minute,
			PlanningPageSize: 50, NodeTimeout: 20 * time.Second,
			BroadcastTimeout: 15 * time.Second,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	fixture.store, fixture.executions, fixture.worker = store, executions, worker
	fixture.node, fixture.broadcaster, fixture.resolver = node, broadcaster, resolver
	fixture.observation, fixture.planning = observation, planning
	return fixture
}

// creditDeposit posts one confirmed inbound transfer to the deposit address, in
// XRPL's exact base58check form — canonical ingestion composes its writer with
// AddressExact, so nothing folds the case on the way in.
func (f *xrplSweepFixture) creditDeposit(t *testing.T, assetID uuid.UUID, amount string) {
	t.Helper()
	key := uuid.New().String()[:8]
	blockHash := f.text(t, `SELECT block_hash FROM chain_blocks WHERE id = ?`, f.blockID)
	txID, eventID := uuid.New(), uuid.New()
	// An XRPL transaction id is a 32-byte SHA-512Half, so 64 hex characters —
	// the same width as an EVM hash, which is why migration 102 changed no hash
	// CHECK at all.
	//
	// The WHOLE key is repeated, not its first two characters: two characters is
	// 256 distinct hashes, and this helper is called twice by the repeat-sweep
	// test, so uq_chain_transactions_chain_hash would reject the seed roughly one
	// run in 256 as a "duplicate key" failure inside a fixture that looks nothing
	// like the property under test.
	txHash := "0x" + strings.Repeat(key, 8)
	mustExecSweep(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, effective_policy_id, effective_policy_version,
			confirmation_mode, required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'confirmed', ?, 1, 'count', 1, 1, 0, 100,
			now(), now(), false, now(), now())`,
		txID, f.blockchainID, txHash, f.blockID, f.blockPosition, blockHash, f.policyID)
	mustExecSweep(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, event_key,
			tx_id, event_kind, source, status, finality, allowlist_revision,
			event_time, created_at, updated_at, chain_transaction_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, 'transfer', 'node', 'canonical',
			'finalized', 1, now(), now(), now(), ?)`,
		eventID, f.blockchainID, f.blockID, f.blockPosition, blockHash,
		"xrpl-credit-"+key, txHash, txID)
	mustExecSweep(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			wallet_id, address, amount, raw_amount, kind, created_at
		) VALUES (?, ?, ?, ?, 0, ?, ?, ?, ?::numeric, ?, 'balance_delta', now())`,
		uuid.New(), f.blockchainID, eventID, "xrpl-credit-effect-"+key, assetID,
		f.depositRowID, f.deposit.address, amount, amount)
}

// advanceChain moves the canonical head to a later ledger and points the
// checkpoint at it, so effects written afterwards are visible to the next
// observation.
//
// It exists because the confirmed-effects projection only sums effects at or
// before the REFERENCE block. A fixture that left the head where it was would
// hide the money leaving the account — and a second round planning against a
// balance that never fell is exactly the bug a swept-twice test is for.
func (f *xrplSweepFixture) advanceChain(t *testing.T, position int64) {
	t.Helper()
	blockID := uuid.New()
	blockHash := "0x" + strings.Repeat("7e", 32)
	mustExecSweep(t, f.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, now(), 'canonical', 'finalized', now(), now())`,
		blockID, f.blockchainID, position, blockHash, "0x"+strings.Repeat("7f", 32))
	mustExecSweep(t, f.db, `
		UPDATE chain_sync_checkpoints
		   SET version = version + 1, next_position = ?, last_block_id = ?,
		       last_block_hash = ?, observed_position = ?, observed_hash = ?,
		       node_heads_observed_at = now(), last_successful_scan_at = now(),
		       updated_at = now()
		 WHERE blockchain_id = ? AND stream = ?`,
		position+1, blockID, blockHash, position, blockHash,
		f.blockchainID, XRPLProfile.CheckpointStream)
	f.blockID, f.blockPosition = blockID, position
}

// enrol opens the session and advances planning until the deposit account is a
// queued item, then records which item and session it became.
//
// It goes through the WORKER's own session tick rather than through
// QueueSession directly, because that tick is what closes a finished round
// before opening the next one — and a lane that only ever opened them would
// sweep each address exactly once.
func (f *xrplSweepFixture) enrol(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	if err := f.worker.QueueSessions(ctx); err != nil {
		t.Fatalf("queue the XRPL sweep session: %v", err)
	}
	for attempt := 0; attempt < 4; attempt++ {
		if err := f.worker.PlanNext(ctx); err != nil {
			t.Fatalf("advance XRPL planning: %v", err)
		}
		if f.scalar(t, `
			SELECT count(*) FROM evm_sweep_items
			 WHERE blockchain_id = ? AND status = 'queued'
		`, f.blockchainID) == 1 {
			break
		}
	}
	if got := f.scalar(t, `
		SELECT count(*) FROM evm_sweep_items
		 WHERE blockchain_id = ? AND status = 'queued'
	`, f.blockchainID); got != 1 {
		t.Fatalf("XRPL planning enrolled %d queued items, want 1", got)
	}
	f.itemID = uuid.MustParse(f.text(t, `
		SELECT id::text FROM evm_sweep_items
		 WHERE blockchain_id = ? AND status = 'queued'
	`, f.blockchainID))
	f.sessionID = uuid.MustParse(f.text(t, `
		SELECT session_id::text FROM evm_sweep_items WHERE id = ?
	`, f.itemID))
}

// sweepToBroadcast runs the real lane: enrol, observe, plan, hold the fee, then
// sign and submit. It returns the exact signed hash, which is the only handle
// settlement joins on.
func (f *xrplSweepFixture) sweepToBroadcast(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	f.enrol(t)
	if err := f.worker.ReserveNext(ctx); err != nil {
		t.Fatalf("reserve the XRP consolidation: %v", err)
	}
	if got := f.scalar(t, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE blockchain_id = ? AND status = 'active'
	`, f.blockchainID); got != 1 {
		t.Fatalf("reservation did not hold a fee: %d active holds", got)
	}
	if err := f.worker.ProcessNext(ctx); err != nil {
		t.Fatalf("broadcast the XRP consolidation: %v", err)
	}
	hash := f.text(t, `
		SELECT intent.tx_hash
		  FROM evm_sweep_signed_transaction_intents AS intent
		  JOIN evm_sweep_leg_executions AS execution
		    ON execution.id = intent.evm_sweep_leg_execution_id
		 WHERE execution.blockchain_id = ? AND execution.status = 'broadcast'
	`, f.blockchainID)
	// 64 hex characters plus the 0x prefix. A 130-character value here would mean
	// the lane wrote a Solana-shaped hash and settlement could never join it.
	if !strings.HasPrefix(hash, "0x") || len(hash) != 66 {
		t.Fatalf("no broadcast XRPL consolidation intent: %q", hash)
	}
	return hash
}

// observeOutcome writes the confirmed transaction, its fee effect and the
// posting canonical ingestion would have produced, so settlement has something
// exact to charge the hold against.
//
// The SENDER is the deposit account, not the treasury. On XRPL the account that
// signs is the account that pays, so sweepSettlementSenderMatches compares the
// leg's SOURCE — the opposite of Solana, where message account zero is the fee
// payer and the treasury.
func (f *xrplSweepFixture) observeOutcome(
	t *testing.T, txHash string, feeDrops int64, succeeded bool,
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
	feeDisplay := decimal.NewFromInt(feeDrops).Shift(-6).String()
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
		f.deposit.address, feeDisplay, feeDisplay, f.policyID, version,
		required, required)
	mustExecSweep(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash,
			chain_transaction_id, event_key, tx_id, event_kind, source, status,
			finality, allowlist_revision, event_time, created_at, updated_at
		) VALUES (?, ?, ?, 42, ?, ?, ?, ?, 'xrpl_transaction_fee', 'node',
			'canonical', 'finalized', 1, now(), now(), now())`,
		eventID, f.blockchainID, blockID, blockHash, txID,
		"xrpl:"+txHash+":fee", txHash)
	mustExecSweep(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			wallet_id, address, amount, raw_amount, kind, created_at
		) VALUES (?, ?, ?, ?, 0, ?, NULL, ?, (-?::numeric), ?, 'fee', now())`,
		effectID, f.blockchainID, eventID, "payer:"+f.deposit.address,
		f.nativeAsset, f.deposit.address, feeDisplay, "-"+feeDisplay)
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
		feeDisplay, feeDisplay, effectID, xrplSweepFixtureOwner)

	if !succeeded {
		// A failed Payment burns its fee and delivers nothing, so there is no
		// transfer effect to write. That absence is the property the fee-only test
		// asserts, and inventing one here would make the assertion vacuous.
		return
	}
	// The money actually leaving the deposit account. Without it the
	// confirmed-effects sum never falls, and a second round would plan against a
	// balance the account no longer has — which is precisely the bug a
	// swept-twice test exists to catch, so the fixture must not paper over it.
	sweptDisplay := f.text(t, `
		SELECT amount_atomic::text FROM evm_sweep_native_plans AS plan
		  JOIN evm_sweep_leg_executions AS execution
		    ON execution.native_plan_id = plan.id
		  JOIN evm_sweep_signed_transaction_intents AS intent
		    ON intent.evm_sweep_leg_execution_id = execution.id
		 WHERE intent.tx_hash = ?`, txHash)
	swept, err := decimal.NewFromString(sweptDisplay)
	if err != nil {
		t.Fatalf("read the swept amount for %s: %v", txHash, err)
	}
	transferAmount := swept.Shift(-6).String()
	transferEventID, transferEffectID := uuid.New(), uuid.New()
	mustExecSweep(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash,
			chain_transaction_id, event_key, tx_id, event_kind, source, status,
			finality, allowlist_revision, event_time, created_at, updated_at
		) VALUES (?, ?, ?, 42, ?, ?, ?, ?, 'transfer', 'node',
			'canonical', 'finalized', 1, now(), now(), now())`,
		transferEventID, f.blockchainID, blockID, blockHash, txID,
		"xrpl:"+txHash+":transfer", txHash)
	mustExecSweep(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			wallet_id, address, amount, raw_amount, kind, created_at
		) VALUES (?, ?, ?, ?, 0, ?, ?, ?, (-?::numeric), ?, 'balance_delta', now())`,
		transferEffectID, f.blockchainID, transferEventID,
		"xrpl-sweep-out-"+txHash[2:10], f.nativeAsset, f.depositRowID,
		f.deposit.address, transferAmount, "-"+transferAmount)
}

// TestAnXRPConsolidationRetainsTheAccountReserve is the whole lane's reason for
// existing, driven through the real store methods.
//
// It asserts the EXACT accounting rather than "a plan was made". The reserve is
// what the goal forbids moving below, so a plan that swept one drop too much
// would still be a plan, would still satisfy every shape CHECK, and would still
// fail on chain with tecINSUFFICIENT_RESERVE after burning its fee — on every
// retry, forever.
func TestAnXRPConsolidationRetainsTheAccountReserve(t *testing.T) {
	fixture := newXRPLSweepFixture(t)
	fixture.enrol(t)
	ctx := context.Background()

	observed, err := fixture.store.ObserveXRPLNativeBalance(
		ctx, fixture.itemID, fixture.observation,
	)
	if err != nil {
		t.Fatalf("observe the XRPL deposit account: %v", err)
	}
	if observed.Observation.ID == uuid.Nil {
		t.Fatal("the observation produced no row")
	}
	// The node was asked about the DEPOSIT account, not the treasury. Asking the
	// wrong one would read a healthy balance and plan a sweep of money that is
	// not there.
	if len(fixture.node.askedFor) != 1 ||
		fixture.node.askedFor[0] != fixture.deposit.address {
		t.Fatalf("the lane read %v, want exactly [%s]",
			fixture.node.askedFor, fixture.deposit.address)
	}
	// The reserve came back from the DATABASE's generated column, so this proves
	// the column's arithmetic, not this process's.
	if observed.ReserveDrops != xrplSweepReserveDrops {
		t.Fatalf("the recorded reserve is %d drops, want %d (base %d + %d objects * %d)",
			observed.ReserveDrops, xrplSweepReserveDrops,
			xrplSweepReserveBase, xrplSweepOwnerCount, xrplSweepReserveIncr)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM xrpl_sweep_account_reserves
		 WHERE balance_observation_id = ? AND account_address = ?
	`, observed.Observation.ID, fixture.deposit.address); got != 1 {
		t.Fatalf("the observation recorded %d reserve rows, want 1", got)
	}

	plan, _, err := fixture.store.PlanXRPLNativeLeg(
		ctx, fixture.itemID, observed.Observation.ID, fixture.planning,
	)
	if err != nil {
		t.Fatalf("plan the XRP consolidation: %v", err)
	}
	if plan.Outcome != models.EVMSweepNativePlanOutcomeTransfer {
		t.Fatalf("the plan's outcome is %q, want a transfer", plan.Outcome)
	}
	// Every number is read back off the PERSISTED plan, and each is checked
	// against a literal rather than against a re-derivation of the same
	// expression the planner used.
	assertXRPLDrops(t, "balance ceiling",
		plan.BalanceCeilingAtomic.Coefficient(), xrplSweepConfirmedDrops)
	assertXRPLDrops(t, "retain", plan.RetainAmountAtomic.Coefficient(), xrplSweepRetainDrops)
	assertXRPLDrops(t, "maximum fee",
		plan.MaximumFeeAtomic.Coefficient(), xrplSweepFeeDrops)
	assertXRPLDrops(t, "amount", plan.AmountAtomic.Coefficient(), xrplSweepAmountDrops)
	if plan.FeeMode != xrplDropsFeeMode {
		t.Fatalf("the plan's fee mode is %q, want %q", plan.FeeMode, xrplDropsFeeMode)
	}
	if plan.GasLimit != 0 {
		t.Fatalf("the plan carries gas limit %d; XRPL has no gas dimension", plan.GasLimit)
	}
	// The retain is the SUM, not either input. A planner that used only the
	// reserve, or only the policy, produces a number this refuses.
	if plan.RetainAmountAtomic.Coefficient().Cmp(big.NewInt(xrplSweepReserveDrops)) == 0 {
		t.Fatal("the plan retained only the reserve and dropped the policy's own retain")
	}
	if plan.RetainAmountAtomic.Coefficient().Cmp(
		big.NewInt(xrplSweepPolicyRetainDrops)) == 0 {
		t.Fatal("the plan retained only the policy amount and ignored the account reserve")
	}
	// And the account is never swept below its reserve, stated as the property
	// rather than as the arithmetic that produced it.
	left := new(big.Int).Sub(
		plan.BalanceCeilingAtomic.Coefficient(), plan.AmountAtomic.Coefficient())
	left.Sub(left, plan.MaximumFeeAtomic.Coefficient())
	if left.Cmp(big.NewInt(xrplSweepReserveDrops)) < 0 {
		t.Fatalf("the consolidation leaves %s drops, below the %d drop reserve",
			left, xrplSweepReserveDrops)
	}

	reservation, _, err := fixture.store.ReserveLatestXRPLNativePlan(ctx, ReservePlanRequest{
		ItemID:           fixture.itemID,
		ObservationID:    observed.Observation.ID,
		ReservationToken: sweepReservationToken(fixture.itemID, "xrpl-sweep-reservation:1"),
		ReservedBy:       xrplSweepFixtureOwner,
	}, fixture.planning)
	if err != nil {
		t.Fatalf("reserve the XRP consolidation fee: %v", err)
	}
	if reservation.ID == uuid.Nil {
		t.Fatal("the reservation produced no row")
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE blockchain_id = ? AND status = 'active'
	`, fixture.blockchainID); got != 1 {
		t.Fatalf("the lane holds %d active fee reservations, want 1", got)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_items
		 WHERE id = ? AND status = 'reserved'
	`, fixture.itemID); got != 1 {
		t.Fatal("the item was not moved to reserved")
	}
}

// TestAnXRPConsolidationSignsAndSubmitsItsOwnBytes is the signing half.
//
// The hash is re-derived from the BROADCAST BYTES rather than trusted from the
// row, because that is the whole point of HashSignedBlob: the bytes column and
// the hash column are two separate claims until something binds them, and
// settlement joins on the second while a rebroadcast sends the first.
func TestAnXRPConsolidationSignsAndSubmitsItsOwnBytes(t *testing.T) {
	fixture := newXRPLSweepFixture(t)
	hash := fixture.sweepToBroadcast(t)

	if fixture.broadcaster.calls != 1 {
		t.Fatalf("the lane submitted %d times, want 1", fixture.broadcaster.calls)
	}
	raw, err := hex.DecodeString(fixture.broadcaster.lastBlob)
	if err != nil {
		t.Fatalf("the submitted blob is not hex: %v", err)
	}
	derived, err := xrploutbound.HashSignedBlob(raw)
	if err != nil {
		t.Fatalf("hash the submitted blob: %v", err)
	}
	if derived != hash {
		t.Fatalf("the persisted hash %s is not the hash of the submitted bytes %s",
			hash, derived)
	}
	// The persisted bytes are the submitted bytes. A rebroadcast sends this
	// column, so a lane that submitted a re-rendering would send different bytes
	// on a retry and produce a second includable transaction.
	var stored []byte
	if err := fixture.db.Raw(`
		SELECT signed_transaction_bytes FROM evm_sweep_signed_transaction_intents
		 WHERE blockchain_id = ? AND tx_hash = ?
	`, fixture.blockchainID, hash).Row().Scan(&stored); err != nil {
		t.Fatalf("read the persisted bytes: %v", err)
	}
	if len(stored) == 0 || string(stored) != string(raw) {
		t.Fatal("the persisted bytes are not the bytes that were submitted")
	}

	// THE TRANSACTION, read off the wire rather than re-derived from the row that
	// produced it. Each literal below is what the ledger will act on; a test that
	// compared these against the plan columns would agree with a builder that put
	// the wrong number in both places.
	signed, fields := decodeSignedXRPLPayment(t, fixture.broadcaster.lastBlob)
	if signed.TransactionType != "Payment" {
		t.Fatalf("the lane signed a %q, not a Payment", signed.TransactionType)
	}
	if signed.Account != fixture.deposit.address {
		t.Fatalf("the signed transaction spends %s, want the deposit account %s",
			signed.Account, fixture.deposit.address)
	}
	if signed.Destination != fixture.treasury.address {
		t.Fatalf("the signed Payment pays %s, want the treasury %s",
			signed.Destination, fixture.treasury.address)
	}
	if want := strconv.FormatInt(xrplSweepAmountDrops, 10); signed.Amount != want {
		t.Fatalf("the signed Payment moves %s drops, want %s", signed.Amount, want)
	}
	if want := strconv.FormatInt(xrplSweepFeeDrops, 10); signed.Fee != want {
		t.Fatalf("the signed Payment burns %s drops of fee, want %s", signed.Fee, want)
	}
	if signed.Sequence != xrplSweepAccountSequence {
		t.Fatalf("the signed Payment carries sequence %d, want %d",
			signed.Sequence, xrplSweepAccountSequence)
	}
	if int64(signed.LastLedgerSequence) != xrplSweepLastLedger {
		t.Fatalf("the signed Payment expires at ledger %d, want %d",
			signed.LastLedgerSequence, xrplSweepLastLedger)
	}
	if signed.TxnSignature == "" || signed.SigningPubKey == "" {
		t.Fatal("the blob carries no signature; the ledger would refuse it as unsigned")
	}
	// THE RESERVE, stated over the numbers actually signed. Every other statement
	// of this rule in the suite reads a column the planner wrote; this one reads
	// what the account will really be left with.
	amountDrops, err := strconv.ParseInt(signed.Amount, 10, 64)
	if err != nil {
		t.Fatalf("the signed amount %q is not a drops integer: %v", signed.Amount, err)
	}
	feeDrops, err := strconv.ParseInt(signed.Fee, 10, 64)
	if err != nil {
		t.Fatalf("the signed fee %q is not a drops integer: %v", signed.Fee, err)
	}
	if left := xrplSweepNodeDrops - amountDrops - feeDrops; left < xrplSweepReserveDrops {
		t.Fatalf("the signed Payment leaves %d drops against a %d drop reserve",
			left, xrplSweepReserveDrops)
	}
	// And nothing that would let the ledger deliver less than that amount, or
	// route it by tag. Absence is asserted rather than assumed: this lane credits
	// the treasury with the planned figure, so a partial payment would book money
	// that never arrived.
	for _, forbidden := range []string{
		"SendMax", "DeliverMin", "DestinationTag", "Flags", "Paths",
	} {
		if value, present := fields[forbidden]; present {
			t.Fatalf("the signed Payment carries %s = %v", forbidden, value)
		}
	}

	// ONE identity was resolved, and it was the deposit wallet. An XRPL Payment
	// names one account: the treasury signs nothing, so a lane that resolved its
	// key would be holding a key it has no use for.
	if role := fixture.resolver.roles[fixture.deposit.address]; role != SignerRoleDepositWallet {
		t.Fatalf("the deposit wallet was resolved as %q", role)
	}
	if _, resolved := fixture.resolver.roles[fixture.treasury.address]; resolved {
		t.Fatal("the lane resolved the treasury's key; an XRPL consolidation needs one signature")
	}

	// The sidecar exists and pins the fence the bytes cannot be queried for.
	if got := fixture.scalar(t, `
		SELECT count(*) FROM xrpl_sweep_transaction_intents
		 WHERE blockchain_id = ? AND transaction_hash = ?
		   AND account_sequence = ? AND last_ledger_sequence = ?
		   AND signed_at_ledger = ? AND fee_drops = ? AND source_address = ?
	`, fixture.blockchainID, hash, int64(xrplSweepAccountSequence),
		xrplSweepLastLedger, int64(xrplSweepValidatedLedger),
		xrplSweepFeeDrops, fixture.deposit.address); got != 1 {
		t.Fatal("the consolidation pinned no account sequence and ledger window")
	}
	// The intent carries the protocol vocabulary migration 102 admits, and NO
	// account nonce — XRPL's sequence lives in the sidecar, not in the shared
	// allocation column.
	if protocol := fixture.text(t, `
		SELECT protocol FROM evm_sweep_signed_transaction_intents
		 WHERE blockchain_id = ? AND tx_hash = ?
	`, fixture.blockchainID, hash); protocol != "xrpl" {
		t.Fatalf("the intent claims protocol %q", protocol)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_nonce_allocations
		 WHERE blockchain_id = ? AND nonce IS NOT NULL
	`, fixture.blockchainID); got != 0 {
		t.Fatalf("%d XRPL sweep allocations were assigned an account nonce", got)
	}
}

// TestAnXRPConsolidationRefusesAKeyForAnotherAccount is the signer/execution
// identity guard, on its own.
//
// The custody layer is made to answer with a real, usable key — for the WRONG
// account. That is the shape a derivation-index bug takes: every address is
// valid, every signature verifies, and the transaction is simply signed by
// somebody who does not own the money. On XRPL the ledger would refuse it as
// tefBAD_AUTH after the lane recorded it as sent.
//
// The refusal is asserted BY NAME. Without the guard the SDK's own account check
// still stops the signing, but it reports a signing failure — a retryable class
// this lane retries forever — instead of a custody inconsistency, and the guard
// itself would be dead code nothing exercised.
func TestAnXRPConsolidationRefusesAKeyForAnotherAccount(t *testing.T) {
	fixture := newXRPLSweepFixture(t)
	ctx := context.Background()
	fixture.enrol(t)
	if err := fixture.worker.ReserveNext(ctx); err != nil {
		t.Fatalf("reserve the XRP consolidation: %v", err)
	}
	lease, err := fixture.executions.ClaimPreparation(
		ctx, xrplSweepFixtureOwner, 2*time.Minute, []uuid.UUID{fixture.blockchainID},
	)
	if err != nil || lease == nil {
		t.Fatalf("claim the XRP consolidation for signing: lease=%v err=%v", lease, err)
	}

	// The treasury's key, handed back for the deposit account's identity.
	fixture.resolver.keys[fixture.deposit.address] = fixture.treasury
	_, err = fixture.executions.PrepareXRPLSignedAttempt(ctx, *lease, fixture.planning)
	if !errors.Is(err, ErrCustodyIdentity) {
		t.Fatalf("a key for another account produced %v, want ErrCustodyIdentity", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_signed_transaction_intents
		 WHERE blockchain_id = ?`, fixture.blockchainID); got != 0 {
		t.Fatalf("%d intents were signed by a key for another account", got)
	}

	// And the SAME lease signs once custody answers correctly, so the refusal is
	// the identity mismatch rather than a wedged execution or a stale lease.
	fixture.resolver.keys[fixture.deposit.address] = fixture.deposit
	attempt, err := fixture.executions.PrepareXRPLSignedAttempt(
		ctx, *lease, fixture.planning,
	)
	if err != nil || attempt == nil {
		t.Fatalf("the lane refused a correctly resolved key: %v", err)
	}
	// The bytes are signed by the account that owns the money, proved off the wire
	// rather than off the row the signer was chosen from.
	signed, _ := decodeSignedXRPLPayment(t, strings.ToUpper(
		hex.EncodeToString(attempt.SignedTransactionBytes())))
	if signed.Account != fixture.deposit.address {
		t.Fatalf("the recovered consolidation spends %s, want %s",
			signed.Account, fixture.deposit.address)
	}
}

// sweepToSignature runs the lane to a COMMITTED signature and stops there,
// which is the state a worker is in the instant before it submits.
//
// It claims and prepares explicitly rather than calling ProcessNext, because
// ProcessNext broadcasts — and the crash this models is the one where the
// process died between the two.
func (f *xrplSweepFixture) sweepToSignature(
	t *testing.T,
) (PreparationLease, *PreparedSweepAttempt) {
	t.Helper()
	ctx := context.Background()
	f.enrol(t)
	if err := f.worker.ReserveNext(ctx); err != nil {
		t.Fatalf("reserve the XRP consolidation: %v", err)
	}
	lease, err := f.executions.ClaimPreparation(
		ctx, xrplSweepFixtureOwner, 2*time.Minute, []uuid.UUID{f.blockchainID},
	)
	if err != nil || lease == nil {
		t.Fatalf("claim the XRP consolidation for signing: lease=%v err=%v", lease, err)
	}
	attempt, err := f.executions.PrepareXRPLSignedAttempt(ctx, *lease, f.planning)
	if err != nil || attempt == nil {
		t.Fatalf("sign the XRP consolidation: %v", err)
	}
	return *lease, attempt
}

// TestACrashBetweenSigningAndSubmittingReplaysTheSameXRPEvidence is the recovery
// property, and it is exact rather than approximate.
//
// A worker that died after signing must, on its next claim, hand back the SAME
// bytes and the SAME hash — never a second signature. A second signature would
// carry a second sequence, and two transactions the network can both include is
// how a consolidation moves money twice.
func TestACrashBetweenSigningAndSubmittingReplaysTheSameXRPEvidence(t *testing.T) {
	fixture := newXRPLSweepFixture(t)
	lease, first := fixture.sweepToSignature(t)

	// The resolver is emptied, and the node is made to fail. A replay that needed
	// either would fail here, which is the assertion: recovery is a read of
	// committed evidence, not a re-sign against a fresh account state.
	fixture.resolver.keys = map[string]*xrplSweepKey{}
	fixture.node.readingErr = errors.New("the node is gone")

	replayed, err := fixture.executions.PrepareXRPLSignedAttempt(
		context.Background(), lease, fixture.planning,
	)
	if err != nil {
		t.Fatalf("replay the crashed XRP consolidation: %v", err)
	}
	if replayed.TxHash != first.TxHash {
		t.Fatalf("the replay produced hash %s, want the committed %s",
			replayed.TxHash, first.TxHash)
	}
	if string(replayed.SignedTransactionBytes()) != string(first.SignedTransactionBytes()) {
		t.Fatal("the replay produced different bytes from the ones committed")
	}
	// Re-derived from the REPLAYED bytes, which is what makes the recovery exact:
	// the row's own claim about its hash is not evidence, the hash of its bytes is.
	derived, err := xrploutbound.HashSignedBlob(replayed.SignedTransactionBytes())
	if err != nil {
		t.Fatalf("hash the replayed bytes: %v", err)
	}
	if derived != first.TxHash {
		t.Fatalf("the replayed bytes hash to %s, not to %s", derived, first.TxHash)
	}
	// And exactly one signature exists. A second intent would be a second
	// includable transaction at a second sequence.
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_signed_transaction_intents
		 WHERE blockchain_id = ?`, fixture.blockchainID); got != 1 {
		t.Fatalf("the replay produced %d signed intents, want 1", got)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM xrpl_sweep_transaction_intents
		 WHERE blockchain_id = ?`, fixture.blockchainID); got != 1 {
		t.Fatalf("the replay produced %d sidecars, want 1", got)
	}
}

// TestTheSameXRPDepositAccountIsSweptTwice is the repeatability property.
//
// A session occupies its asset until its enrolment window closes, and
// planning_cutoff_at is frozen at creation — so a lane that never completed a
// session would sweep each address exactly once and every later deposit would be
// invisible forever. That is how the Tron lane shipped, and it LOOKED fixed
// because the shared selector carried the right predicate and had no writer.
func TestTheSameXRPDepositAccountIsSweptTwice(t *testing.T) {
	fixture := newXRPLSweepFixture(t)
	ctx := context.Background()

	first := fixture.sweepToBroadcast(t)
	fixture.observeOutcome(t, first, xrplSweepFeeDrops, true)
	if err := fixture.worker.SettleNext(ctx); err != nil {
		t.Fatalf("settle the first XRP consolidation: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_leg_executions
		 WHERE blockchain_id = ? AND status = 'settled'`, fixture.blockchainID); got != 1 {
		t.Fatalf("%d XRPL consolidations settled, want 1", got)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE blockchain_id = ? AND status = 'active'`, fixture.blockchainID); got != 0 {
		t.Fatalf("%d fee holds are still active after settlement", got)
	}

	// The chain moves on, and a SECOND deposit arrives in the new head. The
	// consolidation that just landed is behind it, so the confirmed-effects sum
	// the next round plans against has already fallen by what was swept.
	fixture.advanceChain(t, 100)
	fixture.creditDeposit(t, fixture.nativeAsset, "40")
	fixture.node.reading.BalanceDrops = xrplSweepSecondNodeDrops
	fixture.node.reading.Sequence = xrplSweepAccountSequence + 1
	fixture.node.reading.ValidatedLedger = xrplSweepValidatedLedger + 100

	second := fixture.sweepToBroadcast(t)
	if second == first {
		t.Fatal("the second consolidation reused the first transaction's identity")
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_sessions WHERE blockchain_id = ?
	`, fixture.blockchainID); got != 2 {
		t.Fatalf("the lane opened %d sessions, want 2 — a second round never started", got)
	}
	// The second signature commits to the NEXT sequence. Reusing the first would
	// be refused by the network as tefPAST_SEQ, and the lane would burn attempts
	// until the window closed.
	if got := fixture.scalar(t, `
		SELECT account_sequence FROM xrpl_sweep_transaction_intents
		 WHERE blockchain_id = ? AND transaction_hash = ?
	`, fixture.blockchainID, second); got != int64(xrplSweepAccountSequence)+1 {
		t.Fatalf("the second consolidation signed sequence %d, want %d",
			got, xrplSweepAccountSequence+1)
	}
	// And the second round planned against what is LEFT, not against the original
	// balance. A lane whose confirmed sum never fell would sweep the same money
	// twice, which is the shape of the bug this test exists for.
	if got := fixture.text(t, `
		SELECT plan.amount_atomic::text
		  FROM evm_sweep_native_plans AS plan
		  JOIN evm_sweep_leg_executions AS execution
		    ON execution.native_plan_id = plan.id
		  JOIN evm_sweep_signed_transaction_intents AS intent
		    ON intent.evm_sweep_leg_execution_id = execution.id
		 WHERE intent.tx_hash = ?`, second); got != "40000000" {
		t.Fatalf("the second consolidation sweeps %s drops, want 40000000 "+
			"(41900020 confirmed - 1900000 retained - 20 fee)", got)
	}
}

// TestAFailedXRPConsolidationSettlesFeeOnly covers the outcome XRPL makes
// unavoidable: the ledger burns the fee whether or not the Payment succeeds.
//
// The leg must still settle, and it must settle for the FEE and nothing else. A
// lane that left a failed execution in `broadcast` would keep its hold forever;
// one that credited the treasury would invent money that never moved.
func TestAFailedXRPConsolidationSettlesFeeOnly(t *testing.T) {
	fixture := newXRPLSweepFixture(t)
	ctx := context.Background()

	hash := fixture.sweepToBroadcast(t)
	fixture.observeOutcome(t, hash, xrplSweepFeeDrops, false)
	if err := fixture.worker.SettleNext(ctx); err != nil {
		t.Fatalf("settle the failed XRP consolidation: %v", err)
	}
	// A failed leg is PARKED for an operator, not marked settled: the money did
	// not move, and calling it settled is the signal a dependent leg would read.
	// What matters for the hold is the next assertion.
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_leg_executions
		 WHERE blockchain_id = ? AND status = 'operator_attention'
		   AND attention_reason_code IS NOT NULL`, fixture.blockchainID); got != 1 {
		t.Fatalf("a failed XRPL consolidation left %d legs awaiting an operator, want 1",
			got)
	}
	// The hold was CONSUMED against the EXACT posting the fee was charged on,
	// and the three rows are joined rather than counted apart: the reservation's
	// settlement posting, the settlement's posting and the network-fee debit
	// canonical ingestion wrote must be one row, for one amount.
	//
	// "No hold is left active" is the weaker statement both outcomes satisfy. A
	// lane that let the money go and handed the fee back would pass it, and the
	// project's balance would silently gain the fee the ledger really burned.
	if got := fixture.scalar(t, `
		SELECT count(*)
		  FROM evm_sweep_fee_reservations AS reservation
		  JOIN evm_sweep_fee_settlements AS settlement
		    ON settlement.fee_reservation_id = reservation.id
		  JOIN project_asset_postings AS posting
		    ON posting.id = settlement.project_asset_posting_id
		   AND posting.id = reservation.settlement_posting_id
		 WHERE reservation.blockchain_id = ? AND reservation.status = 'consumed'
		   AND posting.role = 'network_fee' AND posting.direction = 'debit'
		   AND settlement.amount = posting.amount
	`, fixture.blockchainID); got != 1 {
		t.Fatalf("%d fee holds closed against the exact posting they charged, want 1", got)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE blockchain_id = ? AND status <> 'consumed'`, fixture.blockchainID); got != 0 {
		t.Fatalf("%d fee holds ended in some other state than consumed", got)
	}
	// The fee was charged and nothing else. The only chain_effect for this
	// transaction is the burn, so a lane that credited a transfer would have had
	// to invent it.
	if got := fixture.scalar(t, `
		SELECT count(*) FROM chain_effects AS effect
		  JOIN chain_events AS event ON event.id = effect.event_id
		 WHERE event.chain_transaction_id = (
		           SELECT id FROM chain_transactions
		            WHERE blockchain_id = ? AND tx_hash = ?)
		   AND effect.kind <> 'fee'
	`, fixture.blockchainID, hash); got != 0 {
		t.Fatalf("a failed consolidation recorded %d non-fee effects", got)
	}
}

// TestAReserveThatGrowsBeforeSigningStopsTheSignature is the last moment the
// reserve can be re-checked, and it is checked there.
//
// The plan is immutable and was quoted against the reserve its observation
// recorded. A trust line created between planning and signing raises the reserve
// the ledger will enforce, and honouring the plan would then leave the account
// below it — the Payment fails with tecINSUFFICIENT_RESERVE and burns its fee.
// So the signing boundary asks the LIVE reading, not the recorded one.
func TestAReserveThatGrowsBeforeSigningStopsTheSignature(t *testing.T) {
	fixture := newXRPLSweepFixture(t)
	ctx := context.Background()
	fixture.enrol(t)
	if err := fixture.worker.ReserveNext(ctx); err != nil {
		t.Fatalf("reserve the XRP consolidation: %v", err)
	}

	// The lease is taken once and used twice, which is what a worker does across
	// two ticks: the claim commits on its own, so a rolled-back signing leaves the
	// execution leased and the next attempt reuses it.
	lease, err := fixture.executions.ClaimPreparation(
		ctx, xrplSweepFixtureOwner, 2*time.Minute, []uuid.UUID{fixture.blockchainID},
	)
	if err != nil || lease == nil {
		t.Fatalf("claim the XRP consolidation for signing: lease=%v err=%v", lease, err)
	}

	// Eight more reserve-bearing objects: the reserve is now 3_000_000 drops,
	// which is more than the 2_400_000 the plan would leave behind.
	fixture.node.reading.OwnerCount = xrplSweepOwnerCount + 8
	if _, err := fixture.executions.PrepareXRPLSignedAttempt(
		ctx, *lease, fixture.planning,
	); err == nil {
		t.Fatal("the lane signed a consolidation that leaves the account below its reserve")
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_signed_transaction_intents
		 WHERE blockchain_id = ?`, fixture.blockchainID); got != 0 {
		t.Fatalf("%d intents were signed against a breached reserve", got)
	}

	// And the SAME lease signs once the account releases those objects, so the
	// refusal is the reserve rather than a wedged execution or a stale lease.
	fixture.node.reading.OwnerCount = xrplSweepOwnerCount
	attempt, err := fixture.executions.PrepareXRPLSignedAttempt(
		ctx, *lease, fixture.planning,
	)
	if err != nil {
		t.Fatalf("the lane refused a consolidation that clears the reserve: %v", err)
	}
	if attempt == nil || attempt.TxHash == "" {
		t.Fatal("the cleared consolidation produced no signed attempt")
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_signed_transaction_intents
		 WHERE blockchain_id = ?`, fixture.blockchainID); got != 1 {
		t.Fatalf("%d intents exist after the reserve was released, want 1", got)
	}
}

// TestAPlanThatWouldBreachTheXRPLReserveIsRefusedByName is the guard the lane
// rests on, proved from the database's side.
//
// The Go planner is bypassed on purpose. A guard that only exists in the code
// that computes the value it guards is not a guard; this inserts the plan row
// directly, exactly as a future planner with a subtraction in the wrong place
// would, and requires PostgreSQL to refuse it with a message an operator can act
// on.
func TestAPlanThatWouldBreachTheXRPLReserveIsRefusedByName(t *testing.T) {
	fixture := newXRPLSweepFixture(t)
	fixture.enrol(t)
	ctx := context.Background()

	observed, err := fixture.store.ObserveXRPLNativeBalance(
		ctx, fixture.itemID, fixture.observation,
	)
	if err != nil {
		t.Fatalf("observe the XRPL deposit account: %v", err)
	}

	// One drop short of the reserve, with the rest of the row perfectly
	// well-formed: the conservation identity still holds, so
	// ck_evm_sweep_native_plans_outcome is satisfied and only the reserve trigger
	// can refuse this.
	shortRetain := xrplSweepReserveDrops - 1
	amount := xrplSweepConfirmedDrops - shortRetain - xrplSweepFeeDrops
	err = fixture.insertNativePlan(observed.Observation.ID, shortRetain, amount)
	if err == nil {
		t.Fatal("the database accepted a plan that sweeps XRP below the account reserve")
	}
	message := err.Error()
	for _, required := range []string{
		"may not move XRP below the account reserve",
		fixture.deposit.address,
	} {
		if !strings.Contains(message, required) {
			t.Fatalf("the refusal does not name %q: %s", required, message)
		}
	}

	// And the same row with the reserve exactly covered is ACCEPTED, so the
	// refusal above is the reserve rule rather than a blanket rejection of every
	// hand-built plan. This is the half that makes the negative test non-vacuous:
	// without it, a typo in any other column would produce the same failure.
	exactAmount := xrplSweepConfirmedDrops - xrplSweepReserveDrops - xrplSweepFeeDrops
	if err := fixture.insertNativePlan(
		observed.Observation.ID, xrplSweepReserveDrops, exactAmount,
	); err != nil {
		t.Fatalf("the database refused a plan that retains exactly the reserve: %v", err)
	}
}

// TestAnUnobservedXRPLReserveRefusesBeforeAnythingIsRecorded closes the
// fail-open.
//
// A node that answers the account but not the reserve parameters — an old
// rippled, a proxy that strips server_state — must not read as "this account has
// no reserve". That reading would authorise a sweep to zero, which is the one
// thing this lane exists to prevent, and it would leave immutable evidence
// claiming the reserve was nothing.
func TestAnUnobservedXRPLReserveRefusesBeforeAnythingIsRecorded(t *testing.T) {
	fixture := newXRPLSweepFixture(t)
	fixture.enrol(t)

	fixture.node.reading.ReserveBaseDrops = 0
	fixture.node.reading.ReserveIncrementDrops = 0

	_, err := fixture.store.ObserveXRPLNativeBalance(
		context.Background(), fixture.itemID, fixture.observation,
	)
	if !errors.Is(err, ErrXRPLReserveUnobserved) {
		t.Fatalf("an unobserved reserve produced %v, want ErrXRPLReserveUnobserved", err)
	}
	// Nothing was written. An observation without its reserve is the state the
	// planner cannot proceed from, so recording one would strand the item.
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_balance_observations WHERE blockchain_id = ?
	`, fixture.blockchainID); got != 0 {
		t.Fatalf("%d balance observations were recorded without a reserve", got)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM xrpl_sweep_account_reserves WHERE blockchain_id = ?
	`, fixture.blockchainID); got != 0 {
		t.Fatalf("%d reserve rows were recorded from a node that reported none", got)
	}
}

// TestAGrownXRPLReserveRefuses covers the one direction in which replaying an
// immutable reserve is unsafe.
//
// The reserve rises when the account acquires a ledger object — a trust line
// above all, which is exactly what a deposit account needs before it can receive
// an issued currency. A plan built against the older, smaller reserve would then
// sweep below the new one. Falling is safe and is deliberately not refused.
func TestAGrownXRPLReserveRefuses(t *testing.T) {
	fixture := newXRPLSweepFixture(t)
	fixture.enrol(t)
	ctx := context.Background()

	if _, err := fixture.store.ObserveXRPLNativeBalance(
		ctx, fixture.itemID, fixture.observation,
	); err != nil {
		t.Fatalf("observe the XRPL deposit account: %v", err)
	}

	// One more trust line: the account now owes one more increment.
	fixture.node.reading.OwnerCount = xrplSweepOwnerCount + 1
	_, err := fixture.store.ObserveXRPLNativeBalance(
		ctx, fixture.itemID, fixture.observation,
	)
	if !errors.Is(err, ErrXRPLReserveGrew) {
		t.Fatalf("a grown reserve produced %v, want ErrXRPLReserveGrew", err)
	}

	// And a SMALLER reserve replays cleanly against the recorded one, so the
	// refusal above is the direction and not the comparison.
	fixture.node.reading.OwnerCount = xrplSweepOwnerCount - 1
	replayed, err := fixture.store.ObserveXRPLNativeBalance(
		ctx, fixture.itemID, fixture.observation,
	)
	if err != nil {
		t.Fatalf("a released trust line refused the replay: %v", err)
	}
	if replayed.ReserveDrops != xrplSweepReserveDrops {
		t.Fatalf("the replay reported %d drops of reserve, want the recorded %d",
			replayed.ReserveDrops, xrplSweepReserveDrops)
	}
}

// insertNativePlan writes one plan row directly, with everything except the
// retain and the amount taken from the fixture.
//
// It exists so a test can produce the row a broken planner would, which is the
// only way to prove the database's own guard fires. The generation is 1 because
// this is the first plan for the observation.
func (f *xrplSweepFixture) insertNativePlan(
	observationID uuid.UUID, retainDrops, amountDrops int64,
) error {
	return f.db.Exec(`
		INSERT INTO evm_sweep_native_plans (
			id, evm_sweep_item_id, balance_observation_id, blockchain_id, chain_asset_id,
			plan_generation, outcome, source_address, destination_address,
			eip155_chain_id, sweep_policy_digest, balance_ceiling_atomic,
			minimum_sweep_amount_atomic, retain_amount_atomic, fee_policy, fee_mode,
			fee_provider, fee_policy_digest, fee_observed_block_position,
			fee_observed_block_hash, fee_observed_base_fee_atomic, gas_limit,
			legacy_gas_price_atomic, max_priority_fee_atomic, max_fee_per_gas_atomic,
			maximum_fee_atomic, amount_atomic, fee_quote_started_at, planned_at
		)
		SELECT ?, ?, ?, ?, ?, 1, 'native_transfer', ?, ?, NULL, session.sweep_policy_digest,
		       ?::numeric, 1::numeric, ?::numeric, 'normal', 'xrpl_drops',
		       ?, ?, 1, ?, 0, 0, 0, 0, 0, ?::numeric, ?::numeric,
		       clock_timestamp(), clock_timestamp()
		  FROM evm_sweep_sessions AS session
		 WHERE session.id = ?
	`, uuid.New(), f.itemID, observationID, f.blockchainID, f.nativeAsset,
		f.deposit.address, f.treasury.address,
		xrplSweepConfirmedDrops, retainDrops,
		xrplSweepFixtureProvider, XRPLFeePolicyDigest(xrplSweepFeeDrops),
		"0x"+strings.Repeat("ab", 32),
		xrplSweepFeeDrops, amountDrops, f.sessionID).Error
}

// signedXRPLPayment is a consolidation as the WIRE says it is, rather than as
// the columns that produced it say.
//
// Every field is read back out of the serialization the signature covers. That
// is the only way a test can see the two mutations no column check can: a
// Payment for one drop instead of the balance, and a Payment addressed to a
// stranger. Both still hash correctly, still pin the right sequence, still
// satisfy every CHECK — and both move the money somewhere else.
//
// Amount is a STRING because XRP drops are. An issued currency serializes an
// OBJECT there, so a lane that ever signed one would fail to decode into this
// shape rather than pass quietly — which is the containment migration 92 states
// from the other side.
type signedXRPLPayment struct {
	TransactionType    string `json:"TransactionType"`
	Account            string `json:"Account"`
	Destination        string `json:"Destination"`
	Amount             string `json:"Amount"`
	Fee                string `json:"Fee"`
	Sequence           uint32 `json:"Sequence"`
	LastLedgerSequence uint32 `json:"LastLedgerSequence"`
	SigningPubKey      string `json:"SigningPubKey"`
	TxnSignature       string `json:"TxnSignature"`
}

// decodeSignedXRPLPayment parses a signed blob with the SDK's own binary codec —
// the decoder half of the encoder that produced these bytes.
//
// It returns the typed view AND the raw field map, because the two answer
// different questions: the struct says what the transaction does, and the map
// says what is ABSENT. A SendMax or a partial-payment flag appearing later would
// let the ledger deliver less than the amount this lane then credits, and only
// the map can show they are not there.
func decodeSignedXRPLPayment(
	t *testing.T, blob string,
) (signedXRPLPayment, map[string]any) {
	t.Helper()
	fields, err := binarycodec.Decode(blob)
	if err != nil {
		t.Fatalf("the signed blob is not an XRPL serialization: %v", err)
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		t.Fatalf("re-encode the decoded XRPL fields: %v", err)
	}
	var payment signedXRPLPayment
	if err := json.Unmarshal(encoded, &payment); err != nil {
		t.Fatalf("the signed transaction is not an XRP Payment: %v\n%s", err, encoded)
	}
	return payment, fields
}

func assertXRPLDrops(t *testing.T, name string, got *big.Int, want int64) {
	t.Helper()
	if got == nil || got.Cmp(big.NewInt(want)) != 0 {
		t.Fatalf("the plan's %s is %v drops, want %d", name, got, want)
	}
}
