package treasuryreaders

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func TestMain(m *testing.M) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		fmt.Fprintln(os.Stderr, "failed to start shared postgres:", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

// One family's spelling of its treasury, a deposit address of ours, a token and its block hashes.
type family struct {
	namespace, reference string
	decimals             int
	treasury, ours       string
	standard, tokenKey   string
	token                string
	tokenDecimals        int
	hash                 func(position int64) string
}

var (
	evmFamily = family{
		namespace: "eip155", reference: "11155111", decimals: 18,
		treasury: "0xdb3D8F08b815FA39900935C33A337Ac6BfbbcAbA", ours: "0x2D23690a2960674D90E421DC123ed6FF022d5102",
		standard: "evm_erc20", tokenKey: "contract_address",
		token: "0xaA8E23Fb1079EA71e0a56F48a2aA51851D8433D0", tokenDecimals: 6,
		hash: func(position int64) string { return fmt.Sprintf("0x%064x", position+0xb10c) },
	}
	tronFamily = family{
		namespace: "tron", reference: "0xcd8690dc", decimals: 6,
		treasury: "TEYN11aTrR9Vyuzzxra8fJbxotkGUFmq9o", ours: "TLyqzVGLV1srkB7dToTAEqgDSfPtXRJZYH",
		standard: "tron_trc20", tokenKey: "contract_address",
		token: "TXYZopYRdj2D9XRtbG411XZZ3kM5VkAeBf", tokenDecimals: 6,
		hash: func(position int64) string { return fmt.Sprintf("%064x", position+0x7e0) },
	}
	solanaFamily = family{
		namespace: "solana", reference: "EtWTRABZaYq6iMfeYKouRu166VU2xqa1", decimals: 9,
		treasury: "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM", ours: "4Nd1mBQtrMJVYVfKf2PJy9NZUZdTAsp7D4xWLs4gDB4T",
		standard: "solana_spl", tokenKey: "mint",
		token: "4zMMC9srt5Ri5X14GAgXhaHii3GnPAEERYPJgZJDncDU", tokenDecimals: 6,
		hash: func(position int64) string { return fmt.Sprintf("0x%064x", position+0x501) },
	}
)

// A network as ingestion leaves it: the treasury at wallets index 0, an active token, and a live checkpoint.
type fixture struct {
	db                *gorm.DB
	family            family
	networkID         uuid.UUID
	native, token     uuid.UUID
	policyID          uuid.UUID
	policyVersion     int
	required          int
	canonicalThrough  int64
	finalizedPosition *int64
}

func seedNetwork(t *testing.T, network family) *fixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	f := &fixture{db: db, family: network, networkID: uuid.New(), token: uuid.New()}
	f.native = provisioning.DeriveCanonicalAssetID(f.networkID, "native")
	coinID, tokenCoinID, chainID, suffix := uuid.New(), uuid.New(), uuid.New(), f.networkID.String()[:8]
	testutil.MustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol, is_active)
		VALUES (?, ?, 'Custody Coin', 'CUS', true), (?, ?, 'Custody Token', 'CTK', true)`,
		coinID, "cus-"+suffix, tokenCoinID, "ctk-"+suffix)
	testutil.MustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Custody Chain', 'CUS', ?, true)`, chainID, network.namespace+"-"+suffix, coinID)
	testutil.MustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'Custody reader test', 'CUS', 'testnet')`, f.networkID, chainID)
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: f.networkID, Namespace: network.namespace, Reference: network.reference,
		NativeDecimals: network.decimals, RequiredConfirmations: 1,
		ProvisioningReason: "custody reader test", VerificationSource: "test",
	}}, "custody-reader-test"); err != nil {
		t.Fatalf("provision the network: %v", err)
	}
	if err := db.Raw(`
		SELECT head.policy_id, policy.version, policy.required_confirmation_count
		  FROM confirmation_policy_heads AS head JOIN confirmation_policies AS policy ON policy.id = head.policy_id
		 WHERE head.blockchain_id = ?`, f.networkID).Row().Scan(&f.policyID, &f.policyVersion, &f.required); err != nil {
		t.Fatalf("load the confirmation policy: %v", err)
	}
	testutil.MustExec(t, db, `
		INSERT INTO chain_assets (
			id, blockchain_id, asset_key, standard, amount_model, decimals, identity, registered_revision, coin_id
		) VALUES (?, ?, ?, ?, 'atomic_integer', ?, jsonb_build_object(?::text, ?::text), 1, ?)`,
		f.token, f.networkID, network.standard+":"+network.token, network.standard, network.tokenDecimals,
		network.tokenKey, network.token, tokenCoinID)
	testutil.MustExec(t, db, `
		INSERT INTO chain_asset_states (
			chain_asset_id, blockchain_id, state, allowlist_revision, verified_position, verification
		) VALUES (?, ?, 'active', 1, 0, '{"source":"test"}')`, f.token, f.networkID)
	metaID := uuid.New()
	testutil.MustExec(t, db, `INSERT INTO wallet_meta (id, main_wallet, blockchain_id) VALUES (?, ?, ?)`,
		metaID, network.treasury, f.networkID)
	testutil.MustExec(t, db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 0, 'm/44h/0h/0h/0/0', now(), now()), (?, ?, ?, 1, 'm/44h/0h/0h/0/1', now(), now())`,
		uuid.New(), network.treasury, metaID, uuid.New(), network.ours, metaID)
	return f
}

// Another asset of the family's token standard, with its own identity and lifecycle state.
func (f *fixture) addToken(t *testing.T, identity, state string) uuid.UUID {
	t.Helper()
	id, coinID := uuid.New(), uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO coins (id, code, name, symbol, is_active) VALUES (?, ?, 'Other Token', 'OTK', true)`,
		coinID, "otk-"+id.String()[:8])
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_assets (
			id, blockchain_id, asset_key, standard, amount_model, decimals, identity, registered_revision, coin_id
		) VALUES (?, ?, ?, ?, 'atomic_integer', 6, ?::jsonb, 1, ?)`,
		id, f.networkID, f.family.standard+":"+id.String(), f.family.standard, identity, coinID)
	var reason, verified any = "test_not_active", nil
	if state == "active" {
		reason, verified = nil, 0
	}
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_asset_states (
			chain_asset_id, blockchain_id, state, reason_code, allowlist_revision, verified_position, verification
		) VALUES (?, ?, ?, ?, 1, ?, '{"source":"test"}')`, id, f.networkID, state, reason, verified)
	return id
}

// The scanner through position, every block canonical; the node's finalized head, if any.
func (f *fixture) scanThrough(t *testing.T, position int64, finalized *int64) {
	t.Helper()
	for next := f.canonicalThrough + 1; next <= position; next++ {
		f.block(t, next, f.family.hash(next), "canonical")
	}
	if position > f.canonicalThrough {
		f.canonicalThrough = position
	}
	// The node's head: at least the scanner's, and never below its finality.
	observed := position
	var finalizedHash *string
	if finalized != nil {
		hash := f.family.hash(*finalized)
		finalizedHash = &hash
		observed = max(observed, *finalized)
	}
	var lastBlock uuid.UUID
	if err := f.db.Raw(`
		SELECT id FROM chain_blocks WHERE blockchain_id = ? AND position = ? AND status = 'canonical'`,
		f.networkID, position).Row().Scan(&lastBlock); err != nil {
		t.Fatalf("find block %d: %v", position, err)
	}
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, last_block_id, last_block_hash, allowlist_revision, version,
			observed_position, observed_hash, finalized_position, finalized_hash,
			node_heads_observed_at, last_successful_scan_at, scanner_stale, scanner_lag
		) VALUES (?, ?, ?, ?, ?, ?, 1, 1, ?, ?, ?, ?, now(), now(), false, 0)
		ON CONFLICT (blockchain_id, stream) DO UPDATE
		   SET next_position = EXCLUDED.next_position, last_block_id = EXCLUDED.last_block_id,
		       last_block_hash = EXCLUDED.last_block_hash, observed_position = EXCLUDED.observed_position,
		       observed_hash = EXCLUDED.observed_hash, finalized_position = EXCLUDED.finalized_position,
		       finalized_hash = EXCLUDED.finalized_hash`,
		uuid.New(), f.networkID, "live:"+f.family.namespace+":canonical:v1", position+1, lastBlock,
		f.family.hash(position), observed, f.family.hash(observed), finalized, finalizedHash)
}

func (f *fixture) block(t *testing.T, position int64, hash, status string) {
	t.Helper()
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status, finality)
		VALUES (?, ?, ?, ?, ?, now(), ?, 'provisional')`,
		uuid.New(), f.networkID, position, hash, f.family.hash(position-1), status)
}

// A canonical movement of amount (atomic units) of asset at address in the block at position.
func (f *fixture) movement(t *testing.T, position int64, asset uuid.UUID, address, amount string) {
	t.Helper()
	var blockID uuid.UUID
	if err := f.db.Raw(`
		SELECT id FROM chain_blocks WHERE blockchain_id = ? AND position = ? AND status = 'canonical'`,
		f.networkID, position).Row().Scan(&blockID); err != nil {
		t.Fatalf("find block %d: %v", position, err)
	}
	hash := strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
	txID, eventID := uuid.New(), uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash,
			state, succeeded, effective_policy_id, effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count, remaining_confirmation_count,
			progress_percent, confirmation_calculated_at, scanner_stale, scanner_lag, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'detected', true, ?, ?, 'count', ?, 0, ?, 0, now(), false, 0, now(), now())`,
		txID, f.networkID, hash, blockID, position, f.family.hash(position),
		f.policyID, f.policyVersion, f.required, f.required)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision, event_time
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'custody_fixture_transfer', 'node', 'observed', 'provisional', 1, now())`,
		eventID, f.networkID, blockID, position, f.family.hash(position), txID, "fixture:"+hash, hash)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind
		) VALUES (?, ?, ?, 'fixture:0', 0, ?, ?, ?::numeric, ?, 'balance_delta')`,
		uuid.New(), f.networkID, eventID, asset, address, amount, amount)
}

type custodyRow struct {
	Position  int64   `gorm:"column:position"`
	BlockHash *string `gorm:"column:block_hash"`
	Balance   string  `gorm:"column:balance"`
	Source    string  `gorm:"column:source"`
}

// The asset's reading, or nil when nothing was recorded.
func (f *fixture) custody(t *testing.T, asset uuid.UUID) *custodyRow {
	t.Helper()
	var rows []custodyRow
	if err := f.db.Raw(`
		SELECT position, block_hash, trim_scale(treasury_balance)::text AS balance, source
		  FROM treasury_custody WHERE blockchain_id = ? AND chain_asset_id = ?`,
		f.networkID, asset).Scan(&rows).Error; err != nil {
		t.Fatalf("read the custody reading: %v", err)
	}
	if len(rows) == 0 {
		return nil
	}
	return &rows[0]
}

func (f *fixture) requireCustody(t *testing.T, asset uuid.UUID, position int64, hash, balance string) {
	t.Helper()
	got := f.custody(t, asset)
	if got == nil {
		t.Fatalf("asset %s has no custody reading, want %s at %d", asset, balance, position)
	}
	gotHash := ""
	if got.BlockHash != nil {
		gotHash = *got.BlockHash
	}
	if got.Position != position || gotHash != hash || got.Balance != balance || got.Source != "node" {
		t.Fatalf("custody = %d/%q/%s/%s, want %d/%q/%s/node",
			got.Position, gotHash, got.Balance, got.Source, position, hash, balance)
	}
}

func (f *fixture) requireNoCustody(t *testing.T, asset uuid.UUID) {
	t.Helper()
	if got := f.custody(t, asset); got != nil {
		t.Fatalf("asset %s was recorded at %d with %s, want no reading", asset, got.Position, got.Balance)
	}
}

// Runs a reader as the database role the binary connects with.
func asRuntime(t *testing.T, db *gorm.DB, run func(*gorm.DB) error) error {
	t.Helper()
	var err error
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		err = run(runtime)
	})
	return err
}
