package evmsweep

// The three non-EVM consolidation lanes (Solana, XRPL, Tron) share every row
// the schema needs before a sweep can run and every property a sweep must have
// once it has run. What differs is the chain: its keys, its node stub, how a
// fee is denominated and who pays it. This file holds the shared half, and the
// tests at the bottom run once per lane over the chain-specific fixtures in
// solana_consolidation_test.go, xrpl_consolidation_test.go and
// tron_failed_settlement_test.go.

import (
	"context"
	"fiatless/pkg/chainhash"
	"fmt"
	"strings"
	"testing"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// consolidationSeed is what a lane has to say about itself before the shared
// schema rows can be written.
type consolidationSeed struct {
	coinCode, coinName, symbol string
	chainCode, chainName       string
	network                    string // models.BlockchainNetwork value
	namespace, reference       string // chain_runtime_identities
	checkpointStream           string
	nativeDecimals             int
	signerProfile              string
	coinType                   int
	addressType                string
	treasuryAddress            string
	depositAddress             string
	owner                      string
	seedCredit                 string // the project's opening balance, in display units
	// feeEventKind names the fee effect canonical ingestion writes for this
	// family; keyPrefix is the family's event-key namespace; txHashWidth is how
	// many times an 8-hex key repeats in a fake transaction hash (8 -> 64 hex,
	// 16 -> Solana's 128).
	feeEventKind string
	keyPrefix    string
	txHashWidth  int
	// feePayerIsTreasury: Solana's fee payer is the treasury (it co-signs), the
	// other families burn the fee from the swept account.
	feePayerIsTreasury bool
	// feeEffectNamesWallet: whether the fee effect carries the deposit wallet's
	// row id (Tron) or NULL (a fee the wallet did not own).
	feeEffectNamesWallet bool
}

// consolidationCore is the shared state every lane fixture embeds.
type consolidationCore struct {
	seed         consolidationSeed
	db           *gorm.DB
	store        *Store
	executions   *ExecutionStore
	blockchainID uuid.UUID
	nativeAsset  uuid.UUID
	sweptAsset   uuid.UUID
	projectID    uuid.UUID
	accountID    uuid.UUID
	sessionID    uuid.UUID
	depositID    uuid.UUID
	depositRowID uuid.UUID
	metaID       uuid.UUID
	blockID      uuid.UUID
	policyID     uuid.UUID
	coinID       uuid.UUID
	suffix       string
}

const consolidationFixtureProject = "00000000-0000-0000-0000-000000000001"

// seedConsolidationChain writes the rows every lane needs: the chain and its
// canonical provisioning, the treasury signer binding, one finalized block and
// the checkpoint that names it, the treasury and deposit wallets, the project's
// native account with an opening credit, and the deposit wallet enrolled with a
// completed history sync. The requested asset is left to the caller
// (requestAsset), because Solana's may be a token that does not exist yet.
// blockHash spells a fixture block hash the way this family's scanner stores
// it. Tron writes bare lowercase hex (pkg/chainhash, migration 18); the others
// still store the 0x-prefixed form. A fixture that spells every family's block
// EVM-style is how the sweep observation lane stayed green while its block
// lock could never match a real Tron row.
func (seed consolidationSeed) blockHash(t *testing.T, fill string) string {
	t.Helper()
	raw := strings.Repeat(fill, 32)
	if protocol := chainhash.Protocol(seed.keyPrefix); protocol == chainhash.Tron {
		normalized, err := chainhash.Block(protocol, raw)
		if err != nil {
			t.Fatalf("canonical %s block hash: %v", protocol, err)
		}
		return normalized
	}
	return "0x" + raw
}

func seedConsolidationChain(t *testing.T, seed consolidationSeed) *consolidationCore {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	projectID := uuid.MustParse(consolidationFixtureProject)
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	nativeAsset := provisioning.DeriveCanonicalAssetID(blockchainID, "native")
	testutil.MustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol, is_active)
		VALUES (?, ?, ?, ?, true)`, coinID, seed.coinCode+"-"+suffix, seed.coinName, seed.symbol)
	testutil.MustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, ?, ?, ?, true)`, chainID, seed.chainCode+"-"+suffix, seed.chainName, seed.symbol, coinID)
	testutil.MustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, ?, ?, ?)`,
		blockchainID, chainID, seed.chainName+" consolidation test", seed.symbol, seed.network)
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: seed.namespace, Reference: seed.reference,
		NativeDecimals: seed.nativeDecimals, RequiredConfirmations: 1,
		ProvisioningReason: seed.chainCode + " consolidation test", VerificationSource: "test",
		SweepEnabled: true,
	}}, seed.owner); err != nil {
		t.Fatalf("provision canonical %s configuration: %v", seed.chainName, err)
	}
	path := func(index int) string { return fmt.Sprintf("m/44'/%d'/0'/0/%d", seed.coinType, index) }
	testutil.MustExec(t, db, `
		INSERT INTO chain_signer_bindings (
			blockchain_id, signer_profile, derivation_scheme, coin_type,
			main_address, main_derivation_path, activated_at,
			created_by, change_reason, created_at
		) VALUES (?, ?, 'bip44', ?, ?, ?, now(), ?, 'test binding', now())`,
		blockchainID, seed.signerProfile, seed.coinType, seed.treasuryAddress, path(0), seed.owner)
	blockHash := seed.blockHash(t, "ab")
	blockID, checkpointID := uuid.New(), uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, 1, ?, ?, now(), 'canonical', 'finalized', now(), now())`,
		blockID, blockchainID, blockHash, seed.blockHash(t, "cd"))
	var head struct {
		PolicyID uuid.UUID `gorm:"column:policy_id"`
	}
	if err := db.Raw(`
		SELECT policy_id FROM confirmation_policy_heads WHERE blockchain_id = ?
	`, blockchainID).Scan(&head).Error; err != nil || head.PolicyID == uuid.Nil {
		t.Fatalf("load the confirmation policy head: id=%s err=%v", head.PolicyID, err)
	}
	testutil.MustExec(t, db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, allowlist_revision, version, next_position,
			last_block_id, last_block_hash, observed_position, observed_hash,
			node_heads_observed_at, last_successful_scan_at, scanner_stale,
			scanner_lag, created_at, updated_at
		) VALUES (?, ?, ?, 1, 1, 2, ?, ?, 1, ?, now(), now(), false, 0, now(), now())`,
		checkpointID, blockchainID, seed.checkpointStream, blockID, blockHash, blockHash)
	metaID, treasuryWalletID, depositWalletRowID := uuid.New(), uuid.New(), uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO wallet_meta (id, main_wallet, blockchain_id)
		VALUES (?, ?, ?)`, metaID, seed.treasuryAddress, blockchainID)
	testutil.MustExec(t, db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 0, ?, now(), now())`, treasuryWalletID, seed.treasuryAddress, metaID, path(0))
	testutil.MustExec(t, db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 1, ?, now(), now())`, depositWalletRowID, seed.depositAddress, metaID, path(1))
	accountID := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO project_asset_accounts (
			id, project_id, blockchain_id, chain_asset_id, status, metadata
		) VALUES (?, ?, ?, ?, 'active', '{"consolidation_test":true}'::jsonb)`,
		accountID, projectID, blockchainID, nativeAsset)
	auditID := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO audit_events (
			id, project_id, actor_type, actor_id, action, target_type, target_id,
			metadata, occurred_at, created_at
		) VALUES (?, ?, 'system', ?, 'consolidation.balance.seed', 'project_asset_account',
			?, '{}'::jsonb, now(), now())`,
		auditID, projectID, seed.owner, accountID.String())
	testutil.MustExec(t, db, `
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, project_id, blockchain_id, chain_asset_id,
			direction, amount, raw_amount, role, source_type, audit_event_id,
			created_by, effective_at, created_at
		) VALUES (?, ?, ?, ?, ?, 'credit', ?::numeric, ?, 'adjustment',
			'operator_adjustment', ?, ?, now(), now())`,
		uuid.New(), accountID, projectID, blockchainID, nativeAsset,
		seed.seedCredit, seed.seedCredit, auditID, seed.owner)
	depositID := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO deposit_wallets (
			id, project_id, blockchain_id, wallet_id, external_id,
			requested_address_type, actual_address_type, address, status,
			history_sync_status, history_sync_completed_at, max_attempts,
			next_attempt_at, requested_by, completed_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?,
			'active', 'completed', now() - interval '2 minutes', 10, NULL, ?,
			now() - interval '2 minutes', now() - interval '3 minutes',
			now() - interval '2 minutes')`,
		depositID, projectID, blockchainID, depositWalletRowID,
		seed.chainCode+"-sweep-"+suffix, seed.addressType, seed.addressType,
		seed.depositAddress, seed.owner)
	return &consolidationCore{
		seed: seed, db: db, blockchainID: blockchainID, nativeAsset: nativeAsset,
		sweptAsset: nativeAsset, projectID: projectID, accountID: accountID,
		depositID: depositID, depositRowID: depositWalletRowID, metaID: metaID,
		blockID: blockID, policyID: head.PolicyID, coinID: coinID, suffix: suffix,
	}
}

// requestAsset enrols the deposit wallet for one asset; it is the asset the
// lane's session will sweep.
func (c *consolidationCore) requestAsset(t *testing.T, assetID uuid.UUID) {
	t.Helper()
	testutil.MustExec(t, c.db, `
		INSERT INTO deposit_wallet_requested_assets (
			deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision, created_at
		) VALUES (?, ?, ?, 1, now() - interval '3 minutes')`, c.depositID, c.blockchainID, assetID)
	c.sweptAsset = assetID
}

func (c *consolidationCore) scalar(t *testing.T, query string, args ...any) int64 {
	t.Helper()
	var value int64
	if err := c.db.Raw(query, args...).Scan(&value).Error; err != nil {
		t.Fatalf("count: %v\nquery: %s", err, strings.TrimSpace(query))
	}
	return value
}

func (c *consolidationCore) text(t *testing.T, query string, args ...any) string {
	t.Helper()
	var value string
	if err := c.db.Raw(query, args...).Scan(&value).Error; err != nil {
		t.Fatalf("read: %v\nquery: %s", err, strings.TrimSpace(query))
	}
	return value
}

// creditDeposit writes one confirmed inbound transfer of amount (display
// units) to the deposit wallet in the current head block, which is what the
// confirmed-effects sum the lane plans against is made of.
func (c *consolidationCore) creditDeposit(t *testing.T, assetID uuid.UUID, amount string) {
	t.Helper()
	key := uuid.New().String()[:8]
	var block struct {
		Position int64  `gorm:"column:position"`
		Hash     string `gorm:"column:block_hash"`
	}
	if err := c.db.Raw(`SELECT position, block_hash FROM chain_blocks WHERE id = ?`, c.blockID).
		Scan(&block).Error; err != nil || block.Hash == "" {
		t.Fatalf("read the head block: hash=%q err=%v", block.Hash, err)
	}
	txID, eventID := uuid.New(), uuid.New()
	// Each family spells a hash its own way now (pkg/chainhash). Tron has been
	// converted to its native bare lowercase hex; the others still store the
	// old 0x-prefixed form and move as they are converted, so this asks
	// chainhash for the families it knows and leaves the rest alone.
	txHash := "0x" + strings.Repeat(key, c.seed.txHashWidth)
	if protocol := chainhash.Protocol(c.seed.keyPrefix); protocol == chainhash.Tron {
		normalized, err := chainhash.Transaction(protocol, strings.Repeat(key, c.seed.txHashWidth))
		if err != nil {
			t.Fatalf("canonical %s transaction hash: %v", protocol, err)
		}
		txHash = normalized
	}
	testutil.MustExec(t, c.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, effective_policy_id, effective_policy_version,
			confirmation_mode, required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'confirmed', ?, 1, 'count', 1, 1, 0, 100,
			now(), now(), false, now(), now())`,
		txID, c.blockchainID, txHash, c.blockID, block.Position, block.Hash, c.policyID)
	testutil.MustExec(t, c.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, event_key,
			tx_id, event_kind, source, status, finality, allowlist_revision,
			event_time, created_at, updated_at, chain_transaction_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, 'transfer', 'node', 'canonical',
			'finalized', 1, now(), now(), now(), ?)`,
		eventID, c.blockchainID, c.blockID, block.Position, block.Hash,
		c.seed.keyPrefix+"-credit-"+key, txHash, txID)
	testutil.MustExec(t, c.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			wallet_id, address, amount, raw_amount, kind, created_at
		) VALUES (?, ?, ?, ?, 0, ?, ?, ?, ?::numeric, ?, 'balance_delta', now())`,
		uuid.New(), c.blockchainID, eventID, c.seed.keyPrefix+"-credit-effect-"+key, assetID,
		c.depositRowID, c.seed.depositAddress, amount, amount)
}

// observeOutcome writes what canonical ingestion would after the broadcast
// transaction lands: the confirmed transaction, its fee event and effect, and
// the network-fee debit posting on the project's native account. On every
// family the fee is burned whether or not the transfer succeeded, so the fee
// rows are written either way; the success flag is the transaction's own.
func (c *consolidationCore) observeOutcome(
	t *testing.T, txHash string, feeAtomic int64, succeeded bool,
) {
	t.Helper()
	c.writeOutcome(t, txHash, feeAtomic, succeeded)
}

// writeOutcome is observeOutcome's body; it returns the rows it wrote for the
// one lane (XRPL) that records a transfer effect alongside the fee.
func (c *consolidationCore) writeOutcome(
	t *testing.T, txHash string, feeAtomic int64, succeeded bool,
) (blockID uuid.UUID, txID uuid.UUID, blockHash string) {
	t.Helper()
	blockHash = c.seed.blockHash(t, "5b")
	blockID = uuid.New()
	testutil.MustExec(t, c.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, 42, ?, ?, now(), 'canonical', 'finalized', now(), now())`,
		blockID, c.blockchainID, blockHash, c.seed.blockHash(t, "5c"))
	var required, version int
	if err := c.db.Raw(`
		SELECT policy.required_confirmation_count, policy.version
		  FROM confirmation_policy_heads AS head
		  JOIN confirmation_policies AS policy ON policy.id = head.policy_id
		 WHERE head.blockchain_id = ?
	`, c.blockchainID).Row().Scan(&required, &version); err != nil {
		t.Fatalf("load the confirmation policy: %v", err)
	}
	payer := c.seed.depositAddress
	if c.seed.feePayerIsTreasury {
		payer = c.seed.treasuryAddress
	}
	var payerWallet *uuid.UUID
	if c.seed.feeEffectNamesWallet {
		payerWallet = &c.depositRowID
	}
	txID, eventID, effectID := uuid.New(), uuid.New(), uuid.New()
	feeDisplay := decimal.NewFromInt(feeAtomic).Shift(-int32(c.seed.nativeDecimals)).String()
	testutil.MustExec(t, c.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, succeeded, sender_address, fee, raw_fee,
			effective_policy_id, effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, 42, ?, 'confirmed', ?, ?, ?::numeric, ?, ?, ?,
			'count', ?, ?, 0, 100, now(), now(), false, now(), now())`,
		txID, c.blockchainID, txHash, blockID, blockHash, succeeded,
		payer, feeDisplay, feeDisplay, c.policyID, version, required, required)
	// A fee of zero -- ordinary on Tron, where staked or free bandwidth pays
	// -- leaves the transaction's fee KNOWN at zero and writes no fee event,
	// effect or posting, exactly as the decoder and ingestion do.
	if feeAtomic == 0 {
		return blockID, txID, blockHash
	}
	testutil.MustExec(t, c.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash,
			chain_transaction_id, event_key, tx_id, event_kind, source, status,
			finality, allowlist_revision, event_time, created_at, updated_at
		) VALUES (?, ?, ?, 42, ?, ?, ?, ?, ?, 'node',
			'canonical', 'finalized', 1, now(), now(), now())`,
		eventID, c.blockchainID, blockID, blockHash, txID,
		c.seed.keyPrefix+":"+txHash+":fee", txHash, c.seed.feeEventKind)
	testutil.MustExec(t, c.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			wallet_id, address, amount, raw_amount, kind, created_at
		) VALUES (?, ?, ?, ?, 0, ?, ?, ?, (-?::numeric), ?, 'fee', now())`,
		effectID, c.blockchainID, eventID, "payer:"+payer, c.nativeAsset, payerWallet, payer,
		feeDisplay, "-"+feeDisplay)
	testutil.MustExec(t, c.db, `
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, project_id, blockchain_id, chain_asset_id,
			direction, amount, raw_amount, role, source_type, chain_effect_id,
			created_by, effective_at, created_at
		) VALUES (?, ?, ?, ?, ?, 'debit', ?::numeric, ?, 'network_fee',
			'chain_effect', ?, ?, now(), now())`,
		uuid.New(), c.accountID, c.projectID, c.blockchainID, c.nativeAsset,
		feeDisplay, feeDisplay, effectID, c.seed.owner)
	return blockID, txID, blockHash
}

// ── the lane, as the shared tests see it ─────────────────────────────────

// consolidationLane is what a chain fixture must be able to do for the shared
// properties below to be stated once.
type consolidationLane interface {
	core() *consolidationCore
	sweepToBroadcast(t *testing.T) string
	observeOutcome(t *testing.T, txHash string, feeAtomic int64, succeeded bool)
	// settle runs the lane's settlement once. Lanes whose worker reports a
	// result return it; XRPL settles through its worker and returns nil.
	settle(t *testing.T) *SweepSettlementResult
	// secondDeposit credits the deposit account again and moves whatever
	// chain-specific state (head block, node reading) the next round needs.
	secondDeposit(t *testing.T)
	queueSessions(ctx context.Context) error
	// secondRound plans and, where the lane can, sweeps the second round; it
	// carries the chain-specific assertions of the repeatability property.
	secondRound(t *testing.T, firstSession uuid.UUID)
}

type consolidationLaneCase struct {
	name string
	open func(t *testing.T) consolidationLane
	fee  int64 // the fee the fake chain burns, in atomic units
	// attentionReason is the reason code a failed leg must be parked with; empty
	// means only that a reason is recorded.
	attentionReason string
	// sidecar is the family's signed-intent sidecar table and the immutability
	// refusal it raises; orphanSidecar inserts a sidecar for a signed intent that
	// does not exist and returns the refusal.
	sidecar          string
	sidecarImmutable string
	orphanSidecar    func(t *testing.T, c *consolidationCore) error
	orphanRefusal    string
	extraGuards      func(t *testing.T, c *consolidationCore)
}

func consolidationLanes() []consolidationLaneCase {
	return []consolidationLaneCase{
		{
			name: "solana",
			open: func(t *testing.T) consolidationLane {
				return newSolanaSweepFixture(t, "native", true)
			},
			fee: 10_000, attentionReason: "protocol_execution_failed",
			sidecar:          "solana_sweep_transaction_intents",
			sidecarImmutable: "Solana sweep transaction intents are immutable",
			orphanSidecar: func(t *testing.T, c *consolidationCore) error {
				return c.db.Exec(`
					INSERT INTO solana_sweep_transaction_intents (
						signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id,
						recent_blockhash, last_valid_block_height, fee_payer_address,
						transaction_hash, maximum_fee_lamports, created_at
					) VALUES (?, ?, ?, ?, 1000150, ?, '0x' || repeat('a', 128), 5000, now())`,
					uuid.New(), c.anyExecution(t), c.blockchainID, solanaSweepFixtureMint,
					c.seed.treasuryAddress).Error
			},
			orphanRefusal: "a Solana sweep intent record requires its signed intent",
		},
		{
			name:             "xrpl",
			open:             func(t *testing.T) consolidationLane { return newXRPLSweepFixture(t) },
			fee:              xrplSweepFeeDrops,
			sidecar:          "xrpl_sweep_transaction_intents",
			sidecarImmutable: "XRPL sweep transaction intents are immutable",
			orphanSidecar: func(t *testing.T, c *consolidationCore) error {
				return c.db.Exec(`
					INSERT INTO xrpl_sweep_transaction_intents (
						signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id,
						source_address, account_sequence, signed_at_ledger, last_ledger_sequence,
						fee_drops, transaction_hash, created_at
					) VALUES (?, ?, ?, ?, 77, 4200000, 4200020, 20, '0x' || repeat('a', 64), now())`,
					uuid.New(), c.anyExecution(t), c.blockchainID, c.seed.depositAddress).Error
			},
			orphanRefusal: "an XRPL sweep intent record requires its signed intent",
			extraGuards: func(t *testing.T, c *consolidationCore) {
				// The reserve sidecar is evidence the plan was quoted against.
				err := c.db.Exec(`
					UPDATE xrpl_sweep_account_reserves SET owner_count = owner_count + 1
					 WHERE blockchain_id = ?`, c.blockchainID).Error
				if !refusedWith(err, "55000", "XRPL sweep reserve observations are immutable") {
					t.Fatalf("reserve observation update error = %v, want the immutability refusal", err)
				}
				err = c.db.Exec(`
					INSERT INTO xrpl_sweep_account_reserves (
						balance_observation_id, evm_sweep_item_id, blockchain_id, account_address,
						xrp_balance_drops, owner_count, reserve_base_drops, reserve_increment_drops,
						observed_ledger, created_at
					) SELECT ?, evm_sweep_item_id, blockchain_id, account_address, xrp_balance_drops,
					         owner_count, reserve_base_drops, reserve_increment_drops,
					         observed_ledger, now()
					    FROM xrpl_sweep_account_reserves WHERE blockchain_id = ? LIMIT 1`,
					uuid.New(), c.blockchainID).Error
				if !refusedWith(err, "23503", "an XRPL sweep reserve record requires its balance observation") {
					t.Fatalf("orphan reserve record error = %v, want the observation refusal", err)
				}
			},
		},
		{
			name: "tron",
			open: func(t *testing.T) consolidationLane { return newTronSweepFixture(t) },
			fee:  100_000, attentionReason: "protocol_execution_failed",
			sidecar:          "tron_sweep_transaction_intents",
			sidecarImmutable: "Tron sweep transaction intents are immutable",
			orphanSidecar: func(t *testing.T, c *consolidationCore) error {
				return c.db.Exec(`
					INSERT INTO tron_sweep_transaction_intents (
						signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id,
						ref_block_number, ref_block_bytes, ref_block_hash, transaction_timestamp,
						expiration, transaction_hash, fee_limit_sun, created_at
					) VALUES (?, ?, ?, 1, '\x0001'::bytea, decode(repeat('ab', 8), 'hex'),
						now(), now() + interval '1 minute', '0x' || repeat('a', 64), 1000000, now())`,
					uuid.New(), c.anyExecution(t), c.blockchainID).Error
			},
			orphanRefusal: "a Tron sweep intent record requires its signed intent",
		},
	}
}

func (c *consolidationCore) anyExecution(t *testing.T) uuid.UUID {
	t.Helper()
	return uuid.MustParse(c.text(t, `
		SELECT id::text FROM evm_sweep_leg_executions WHERE blockchain_id = ? LIMIT 1
	`, c.blockchainID))
}

func refusedWith(err error, sqlState, message string) bool {
	return err != nil && strings.Contains(err.Error(), "(SQLSTATE "+sqlState+")") &&
		strings.Contains(err.Error(), message)
}

// ── the shared properties ────────────────────────────────────────────────

// TestAFailedConsolidationSettlesFeeOnly: every family burns the fee whether or
// not the transfer succeeds. The leg must settle for the FEE and nothing else:
// a lane that left a failed execution in `broadcast` would keep its hold
// forever, one that credited the treasury would invent money that never moved,
// and one that marked the leg settled would unlock a dependent leg. The hold is
// consumed against the exact posting the fee was charged on, joined rather
// than counted apart.
func TestAFailedConsolidationSettlesFeeOnly(t *testing.T) {
	for _, lane := range consolidationLanes() {
		t.Run(lane.name, func(t *testing.T) {
			fixture := lane.open(t)
			c := fixture.core()
			hash := fixture.sweepToBroadcast(t)
			fixture.observeOutcome(t, hash, lane.fee, false)
			if result := fixture.settle(t); result != nil && !result.Failed {
				t.Fatalf("a failed %s consolidation was not reported as failed: %+v", lane.name, result)
			}
			if got := c.scalar(t, `
				SELECT count(*) FROM evm_sweep_leg_executions
				 WHERE blockchain_id = ? AND status = 'settled'`, c.blockchainID); got != 0 {
				t.Fatalf("%d failed legs reached 'settled'", got)
			}
			if got := c.scalar(t, `
				SELECT count(*) FROM evm_sweep_leg_executions
				 WHERE blockchain_id = ? AND status = 'operator_attention'
				   AND attention_reason_code IS NOT NULL
				   AND attention_requested_at IS NOT NULL
				   AND (? = '' OR attention_reason_code = ?)`,
				c.blockchainID, lane.attentionReason, lane.attentionReason); got != 1 {
				t.Fatalf("%d failed legs were parked with a stated reason, want 1", got)
			}
			if got := c.scalar(t, `
				SELECT count(*)
				  FROM evm_sweep_fee_reservations AS reservation
				  JOIN evm_sweep_fee_settlements AS settlement
				    ON settlement.fee_reservation_id = reservation.id
				  JOIN project_asset_postings AS posting
				    ON posting.id = settlement.project_asset_posting_id
				   AND posting.id = reservation.settlement_posting_id
				 WHERE reservation.blockchain_id = ? AND reservation.status = 'consumed'
				   AND posting.role = 'network_fee' AND posting.direction = 'debit'
				   AND settlement.amount = posting.amount`, c.blockchainID); got != 1 {
				t.Fatalf("%d fee holds closed against the exact posting they charged, want 1", got)
			}
			if got := c.scalar(t, `
				SELECT count(*) FROM evm_sweep_fee_reservations
				 WHERE blockchain_id = ? AND status <> 'consumed'`, c.blockchainID); got != 0 {
				t.Fatalf("%d fee holds ended in some other state than consumed", got)
			}
			if got := c.scalar(t, `
				SELECT count(*) FROM chain_effects AS effect
				  JOIN chain_events AS event ON event.id = effect.event_id
				 WHERE event.chain_transaction_id = (
				           SELECT id FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?)
				   AND effect.kind <> 'fee'`, c.blockchainID, hash); got != 0 {
				t.Fatalf("a failed consolidation recorded %d non-fee effects", got)
			}
			if got := c.scalar(t, `
				SELECT count(*) FROM evm_sweep_items
				 WHERE blockchain_id = ? AND status = 'settled'`, c.blockchainID); got != 1 {
				t.Fatal("the item did not leave the active sweep lane")
			}
		})
	}
}

// TestASuccessfulConsolidationSettles is the other half, and it is what stops
// the fix behind the test above from being "refuse everything": reading the
// verdict backwards, or refusing every confirmed leg, would pass the failure
// test and silently break every real sweep.
func TestASuccessfulConsolidationSettles(t *testing.T) {
	for _, lane := range consolidationLanes() {
		t.Run(lane.name, func(t *testing.T) {
			fixture := lane.open(t)
			c := fixture.core()
			hash := fixture.sweepToBroadcast(t)
			fixture.observeOutcome(t, hash, lane.fee, true)
			if result := fixture.settle(t); result != nil &&
				(!result.Settled || !result.ItemSettled || result.Failed) {
				t.Fatalf("a successful %s consolidation settled as %+v", lane.name, result)
			}
			if got := c.scalar(t, `
				SELECT count(*) FROM evm_sweep_leg_executions
				 WHERE blockchain_id = ? AND status = 'settled'`, c.blockchainID); got != 1 {
				t.Fatalf("%d successful legs settled, want 1", got)
			}
			if got := c.scalar(t, `
				SELECT count(*) FROM evm_sweep_leg_executions
				 WHERE blockchain_id = ? AND status = 'operator_attention'`, c.blockchainID); got != 0 {
				t.Fatal("a successful leg was parked for an operator")
			}
			if got := c.scalar(t, `
				SELECT count(*) FROM evm_sweep_fee_reservations
				 WHERE blockchain_id = ? AND status = 'active'`, c.blockchainID); got != 0 {
				t.Fatalf("%d fee holds are still active after settlement", got)
			}
		})
	}
}

// TestTheSameDepositAddressIsConsolidatedTwice is the repeatability property.
//
// sweepSessionCandidates requires `completed_at IS NULL`, and the only writer
// of that column is CompleteFinishedSessions — which every lane must call
// itself. A lane that never did would enrol the wallets existing at its first
// tick and be blind to every later deposit forever, while looking correct: the
// shared selector carries the right predicate and has no writer. That is how
// the Tron lane shipped.
func TestTheSameDepositAddressIsConsolidatedTwice(t *testing.T) {
	for _, lane := range consolidationLanes() {
		t.Run(lane.name, func(t *testing.T) {
			fixture := lane.open(t)
			c := fixture.core()
			hash := fixture.sweepToBroadcast(t)
			fixture.observeOutcome(t, hash, lane.fee, true)
			fixture.settle(t)
			first := c.sessionID
			fixture.secondDeposit(t)
			if err := fixture.queueSessions(context.Background()); err != nil {
				t.Fatalf("queue the second %s round: %v", lane.name, err)
			}
			if got := c.scalar(t, `
				SELECT count(*) FROM evm_sweep_sessions
				 WHERE blockchain_id = ? AND id = ? AND completed_at IS NOT NULL
			`, c.blockchainID, first); got != 1 {
				t.Fatal("the finished session never closed its enrolment window")
			}
			// Scoped to the asset under test: a cluster may carry two
			// consolidatable assets, and an unscoped count would pass on the
			// OTHER asset's still-open session and prove nothing about repetition.
			if got := c.scalar(t, `
				SELECT count(*) FROM evm_sweep_sessions
				 WHERE blockchain_id = ? AND chain_asset_id = ? AND id <> ?
				   AND completed_at IS NULL
			`, c.blockchainID, c.sweptAsset, first); got != 1 {
				t.Fatal("no second session opened for the same asset")
			}
			fixture.secondRound(t, first)
		})
	}
}

// TestASweepSidecarIsImmutableAndBoundToItsIntent pins the per-family
// sidecar guards of migration 8: <family>_sweep_transaction_intents_immutable
// and <family>_sweep_transaction_intents_validate. The sidecar is the replay
// evidence (blockhash, sequence, expiration) a restarted worker re-signs
// against; one that could be edited, or that could describe an intent that
// does not exist, would let a second independently includable transaction be
// signed.
func TestASweepSidecarIsImmutableAndBoundToItsIntent(t *testing.T) {
	for _, lane := range consolidationLanes() {
		t.Run(lane.name, func(t *testing.T) {
			fixture := lane.open(t)
			c := fixture.core()
			fixture.sweepToBroadcast(t)
			if got := c.scalar(t, "SELECT count(*) FROM "+lane.sidecar+" WHERE blockchain_id = ?",
				c.blockchainID); got != 1 {
				t.Fatalf("%d sidecar rows after broadcast, want 1", got)
			}
			err := c.db.Exec("UPDATE "+lane.sidecar+" SET transaction_hash = '0x' || repeat('0', 64) WHERE blockchain_id = ?",
				c.blockchainID).Error
			if !refusedWith(err, "55000", lane.sidecarImmutable) {
				t.Fatalf("sidecar update error = %v, want 55000 %q", err, lane.sidecarImmutable)
			}
			err = c.db.Exec("DELETE FROM "+lane.sidecar+" WHERE blockchain_id = ?", c.blockchainID).Error
			if !refusedWith(err, "55000", lane.sidecarImmutable) {
				t.Fatalf("sidecar delete error = %v, want 55000 %q", err, lane.sidecarImmutable)
			}
			if err := lane.orphanSidecar(t, c); !refusedWith(err, "23503", lane.orphanRefusal) {
				t.Fatalf("orphan sidecar error = %v, want 23503 %q", err, lane.orphanRefusal)
			}
			if lane.extraGuards != nil {
				lane.extraGuards(t, c)
			}
		})
	}
}

// ── the replay property ──────────────────────────────────────────────────

// replayLane is a lane whose signing can be interrupted between the signature
// and the send, and asked for the same evidence again.
type replayLane interface {
	core() *consolidationCore
	// signOnce drives the lane to a signed, unsent attempt and returns the lease
	// a restarted worker would still hold.
	signOnce(t *testing.T) (PreparationLease, *PreparedSweepAttempt)
	// replay is the same call the restarted replica makes; a lane may first
	// take away everything a re-sign would need (keys, node) so that recovery
	// is provably a read of committed evidence.
	replay(t *testing.T, lease PreparationLease) *PreparedSweepAttempt
	sidecar() string
	afterReplay(t *testing.T, first, replayed *PreparedSweepAttempt)
}

// TestACrashBetweenSigningAndSubmittingReplaysTheSameEvidence proves the
// replay path. A worker that signed and then died leaves committed evidence
// and a lease that runs out. The retry must hand back the SAME bytes — never a
// second signature, which on these chains is an independently includable
// transaction: a fresh blockhash or sequence is a fresh transaction and the
// network would accept both. Nothing here is injected; the schema will not let
// the lease be shortened, reclaimed or re-fenced once evidence exists
// (protect_evm_sweep_leg_execution), which is precisely the guard that stops a
// second worker signing a SECOND transaction, so recovery is the same call.
func TestACrashBetweenSigningAndSubmittingReplaysTheSameEvidence(t *testing.T) {
	for _, lane := range []struct {
		name string
		open func(t *testing.T) replayLane
	}{
		{"solana", func(t *testing.T) replayLane { return newSolanaSweepFixture(t, "native", true) }},
		{"xrpl", func(t *testing.T) replayLane { return newXRPLSweepFixture(t) }},
	} {
		t.Run(lane.name, func(t *testing.T) {
			fixture := lane.open(t)
			c := fixture.core()
			lease, first := fixture.signOnce(t)
			replayed := fixture.replay(t, lease)
			if replayed.TxHash != first.TxHash {
				t.Fatalf("the replay produced hash %s, want the persisted %s", replayed.TxHash, first.TxHash)
			}
			if string(replayed.SignedTransactionBytes()) != string(first.SignedTransactionBytes()) {
				t.Fatal("the replay produced different bytes; a second signature is a second " +
					"independently includable transaction, and the network would accept both")
			}
			if replayed.SignedTransactionSHA256 != first.SignedTransactionSHA256 {
				t.Fatal("the replay produced a different digest")
			}
			// Exactly one signed intent and one sidecar, ever.
			for _, table := range []string{"evm_sweep_signed_transaction_intents", fixture.sidecar()} {
				if got := c.scalar(t, "SELECT count(*) FROM "+table+" WHERE blockchain_id = ?",
					c.blockchainID); got != 1 {
					t.Fatalf("the replay left %d rows in %s", got, table)
				}
			}
			fixture.afterReplay(t, first, replayed)
		})
	}
}
