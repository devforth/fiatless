package repositories_test

import (
	"context"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/evmsweep"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
	"fiatless/internal/tronoutbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// tronObservationFixture is a canonical Tron network carried to a QUEUED sweep
// item whose deposit address has a REAL confirmed balance in chain_effects.
//
// The confirmed balance being real is the whole point. Every other Tron sweep
// test either asserts a constraint's shape or hands the observation row a
// hardcoded number -- and a hardcoded number cannot catch a query that sums the
// wrong rows.
type tronObservationFixture struct {
	db           *gorm.DB
	blockchainID uuid.UUID
	assetID      uuid.UUID
	itemID       uuid.UUID
	deposit      string
	treasury     string
	credited     *big.Int
}

func seedTronObservationFixture(t *testing.T) tronObservationFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	treasury, deposit := newTronTestSigner(t), newTronTestSigner(t)

	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	assetID := provisioning.DeriveCanonicalAssetID(blockchainID, "native")

	testutil.MustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol, is_active)
		VALUES (?, ?, 'Tronix', 'TRX', true)`, coinID, "trx-"+suffix)
	testutil.MustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Tron', 'TRX', ?, true)`, chainID, "tron-"+suffix, coinID)
	testutil.MustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'Tron sweep observation test', 'TRX', ?)`,
		blockchainID, chainID, string(models.TronTestnetNile))

	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "tron", Reference: "0x2b6653dc",
		// One confirmation, because this fixture's chain is two blocks deep. The
		// observation's reference position is next_position - required_count, and
		// a policy demanding more depth than the chain has returns
		// ErrConfirmationPolicy long before any address predicate runs.
		NativeDecimals: 6, RequiredConfirmations: 1,
		ProvisioningReason: "tron sweep observation test", VerificationSource: "test",
	}}, "tron-sweep-observation-test"); err != nil {
		t.Fatalf("provision canonical Tron configuration: %v", err)
	}
	testutil.MustExec(t, db, `
		UPDATE chain_asset_states SET sweep_enabled = true, updated_at = now()
		 WHERE blockchain_id = ? AND chain_asset_id = ?`, blockchainID, assetID)
	testutil.MustExec(t, db, `
		INSERT INTO chain_signer_bindings (
			blockchain_id, signer_profile, derivation_scheme, coin_type,
			main_address, main_derivation_path, activated_at,
			created_by, change_reason, created_at
		) VALUES (?, 'tron-sweep', 'bip44', 195, ?, ?, now(),
			'tron-sweep-observation-test', 'test binding', now())`,
		blockchainID, treasury.Address(), "m/44'/195'/0'/0/0")

	// Bare lowercase hex: the spelling the Tron scanner stores (pkg/chainhash,
	// migration 18), not the EVM one this fixture used to borrow.
	blockHash := strings.Repeat("ab", 32)
	blockID, policyID, checkpointID := uuid.New(), uuid.Nil, uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, 1, ?, ?, now(), 'canonical', 'finalized', now(), now())`,
		blockID, blockchainID, blockHash, strings.Repeat("cd", 32))
	// provisioning.Seed writes the confirmation policy; the observation binds to
	// its id and version, so the fixture reads rather than invents it. The head
	// row is the authority for which policy version is in force.
	var policyHead struct {
		PolicyID uuid.UUID `gorm:"column:policy_id"`
	}
	if err := db.Raw(`
		SELECT policy_id FROM confirmation_policy_heads WHERE blockchain_id = ?
	`, blockchainID).Scan(&policyHead).Error; err != nil ||
		policyHead.PolicyID == uuid.Nil {
		t.Fatalf("load the confirmation policy head: id=%s err=%v",
			policyHead.PolicyID, err)
	}
	policyID = policyHead.PolicyID
	testutil.MustExec(t, db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, allowlist_revision, version, next_position,
			last_block_id, last_block_hash, observed_position, observed_hash,
			node_heads_observed_at, last_successful_scan_at, scanner_stale,
			scanner_lag, created_at, updated_at
		) VALUES (?, ?, 'live:tron:canonical:v1', 1, 1, 2, ?, ?, 1, ?, now(), now(),
			false, 0, now(), now())`,
		checkpointID, blockchainID, blockID, blockHash, blockHash)

	metaID, treasuryWalletID, depositWalletRowID := uuid.New(), uuid.New(), uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO wallet_meta (id, main_wallet, blockchain_id)
		VALUES (?, ?, ?)`, metaID, treasury.Address(), blockchainID)
	testutil.MustExec(t, db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path,
			created_at, updated_at)
		VALUES (?, ?, ?, 0, ?, now(), now())`,
		treasuryWalletID, treasury.Address(), metaID, "m/44'/195'/0'/0/0")
	testutil.MustExec(t, db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path,
			created_at, updated_at)
		VALUES (?, ?, ?, 1, ?, now(), now())`,
		depositWalletRowID, deposit.Address(), metaID, "m/44'/195'/0'/0/1")

	depositID := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO deposit_wallets (
			id, project_id, blockchain_id, wallet_id, external_id,
			requested_address_type, actual_address_type, address, status,
			history_sync_status, history_sync_completed_at, max_attempts,
			next_attempt_at, requested_by, completed_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, 'tron_base58check', 'tron_base58check', ?,
			'active', 'completed', now() - interval '2 minutes', 10, NULL,
			'tron-sweep-observation-test', now() - interval '2 minutes',
			now() - interval '3 minutes', now() - interval '2 minutes')`,
		depositID, outboundDefaultProjectID, blockchainID, depositWalletRowID,
		"tron-obs-"+suffix, deposit.Address())
	testutil.MustExec(t, db, `
		INSERT INTO deposit_wallet_requested_assets (
			deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision, created_at
		) VALUES (?, ?, ?, 1, now() - interval '3 minutes')`,
		depositID, blockchainID, assetID)

	// THE CONFIRMED DEPOSIT. This is what the observation must find.
	//
	// The address is written in Tron's exact base58check form, because that is
	// what canonical ingestion writes: the Tron runtime composes its writer with
	// canonical.AddressExact, so nothing lowercases it on the way in.
	credited := big.NewInt(10_000_000)
	txID, eventID := uuid.New(), uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, effective_policy_id, effective_policy_version,
			confirmation_mode, required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, 1, ?, 'confirmed', ?, 1, 'count', 1, 1, 0, 100,
			now(), now(), false, now(), now())`,
		txID, blockchainID, "0x"+strings.Repeat("11", 32), blockID, blockHash, policyID)
	testutil.MustExec(t, db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, event_key,
			tx_id, event_kind, source, status, finality, allowlist_revision,
			event_time, created_at, updated_at, chain_transaction_id
		) VALUES (?, ?, ?, 1, ?, ?, ?, 'transfer', 'node',
			'canonical', 'finalized', 1, now(), now(), now(), ?)`,
		eventID, blockchainID, blockID, blockHash,
		"tron-obs-event-"+suffix, "0x"+strings.Repeat("11", 32), txID)
	testutil.MustExec(t, db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			wallet_id, address, amount, raw_amount, kind, created_at
		) VALUES (?, ?, ?, ?, 0, ?, ?, ?, ?::numeric, ?, 'balance_delta', now())`,
		uuid.New(), blockchainID, eventID, "tron-obs-effect-"+suffix, assetID,
		depositWalletRowID, deposit.Address(), "10", "10")

	// The session and item, through the real planning APIs so the fixture cannot
	// disagree with what production would have written.
	store, err := evmsweep.NewStore(db, tronObservationPolicySet(t))
	if err != nil {
		t.Fatal(err)
	}
	session, err := store.QueueSession(context.Background(), evmsweep.QueueSessionRequest{
		ProjectID: outboundDefaultProjectID, BlockchainID: blockchainID,
		ChainAssetID: assetID, RequestToken: uuid.New(),
		CreatedBy: "tron-sweep-observation-test",
	})
	if err != nil {
		t.Fatalf("QueueSession() for a Tron network: %v", err)
	}
	lease, err := store.ClaimPlanningForNetworks(
		context.Background(), "tron-planner", time.Minute, []uuid.UUID{blockchainID},
	)
	if err != nil || lease == nil {
		t.Fatalf("ClaimPlanningForNetworks() lease=%v err=%v", lease, err)
	}
	if _, err := store.AdvancePlanningPage(context.Background(), *lease, 50); err != nil {
		t.Fatalf("AdvancePlanningPage() for a Tron network: %v", err)
	}

	var enrolled struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	if err := db.Raw(`
		SELECT id FROM evm_sweep_items WHERE session_id = ? AND status = 'queued'
	`, session.ID).Scan(&enrolled).Error; err != nil || enrolled.ID == uuid.Nil {
		t.Fatalf("planning enrolled no Tron item: id=%s err=%v", enrolled.ID, err)
	}
	itemID := enrolled.ID

	return tronObservationFixture{
		db: db, blockchainID: blockchainID, assetID: assetID, itemID: itemID,
		deposit: deposit.Address(), treasury: treasury.Address(), credited: credited,
	}
}

func tronObservationPolicySet(t *testing.T) evmsweep.PolicySet {
	t.Helper()
	set, err := evmsweep.NewPolicySet([]evmsweep.AssetPolicy{{
		Namespace: "tron", Reference: "0x2b6653dc", AssetKey: "native",
		MinimumSweepAmount: "0.000001", RetainAmount: "0",
	}})
	if err != nil {
		t.Fatalf("build the Tron sweep policy set: %v", err)
	}
	return set
}

// tronObservationNode answers the two calls ObserveTronNativeBalance makes.
type tronObservationNode struct{ head *big.Int }

func (n tronObservationNode) NetworkReference(context.Context) (string, error) {
	return "0x2b6653dc", nil
}
func (n tronObservationNode) AccountBalanceAtHead(
	context.Context, string,
) (*big.Int, error) {
	return n.head, nil
}
func (n tronObservationNode) TRC20BalanceAtHead(
	context.Context, string, string,
) (*big.Int, error) {
	return big.NewInt(0), nil
}
func (n tronObservationNode) EstimateEnergyAtHead(
	context.Context, string, string, []byte,
) (int64, error) {
	return 0, nil
}
func (n tronObservationNode) FeePricesAtHead(
	context.Context,
) (evmsweep.TronFeePrices, error) {
	return evmsweep.TronFeePrices{BandwidthPerByte: 1000, EnergyPerUnit: 420}, nil
}
func (n tronObservationNode) ReferenceBlockAtHead(
	context.Context,
) (tronoutbound.ReferenceBlock, error) {
	return tronoutbound.ReferenceBlock{Number: 1, ID: make([]byte, 32)}, nil
}

// TestTronObservationSumsTheConfirmedBalanceItActuallyHas is the regression test
// for a critical defect that produced no error anywhere.
//
// loadConfirmedNativeAtomic summed chain_effects with
// `lower(effect.address) = ?` while binding the Tron source address UNFOLDED.
// Tron ingestion stores addresses exactly (canonical.AddressExact), and every
// Tron address begins with an uppercase 'T', so lower(column) could never equal
// the parameter: the sum matched zero rows and returned 0.
//
// Zero is the worst possible wrong answer. The confirmed balance is the
// AUTHORITATIVE figure a plan is built from, so the ceiling became 0, the plan
// outcome became zero_balance, the item was durably marked 'skipped', and the
// worker counted that as ordinary progress. A deposit wallet holding real TRX
// would have been permanently skipped with nothing logged.
//
// A fixture that hardcodes confirmed_effects_balance_atomic cannot catch this.
// This one credits a real chain_effect and requires the observation to find it.
func TestTronObservationSumsTheConfirmedBalanceItActuallyHas(t *testing.T) {
	fixture := seedTronObservationFixture(t)
	store, err := evmsweep.NewStore(fixture.db, tronObservationPolicySet(t))
	if err != nil {
		t.Fatal(err)
	}
	network, err := evmsweep.NewTronObservationNetwork(
		fixture.blockchainID, "0x2b6653dc", "tron-sweep-grpc",
		tronObservationNode{head: fixture.credited},
	)
	if err != nil {
		t.Fatal(err)
	}

	observation, replayed, err := store.ObserveTronNativeBalance(
		t.Context(), fixture.itemID, network,
	)
	if err != nil {
		t.Fatalf("ObserveTronNativeBalance(): %v", err)
	}
	if replayed {
		t.Fatal("the first observation reported itself as a replay")
	}

	confirmed := observation.ConfirmedEffectsBalanceAtomic.Coefficient()
	if confirmed.Sign() == 0 {
		t.Fatal(
			"the confirmed balance summed to ZERO against a funded address -- " +
				"the effect address predicate is folding case again",
		)
	}
	if confirmed.Cmp(fixture.credited) != 0 {
		t.Fatalf("confirmed balance = %s, want the credited %s",
			confirmed, fixture.credited)
	}
	if observation.SourceAddress != fixture.deposit {
		t.Fatalf("observation source = %q, want the exact base58check %q",
			observation.SourceAddress, fixture.deposit)
	}
	// The observation must carry NO EIP-155 fence: Tron has no chain id, and the
	// schema's chain-identity pairing refuses a value here.
	if observation.EIP155ChainID != nil {
		t.Fatalf("the Tron observation carries an EIP-155 fence of %d",
			*observation.EIP155ChainID)
	}
}

// TestTronObservationRefusesAHeadBalanceBelowTheLedger covers the one-sided
// cross-check, and doubles as proof that the confirmed sum above is load
// bearing rather than decorative.
//
// If the confirmed balance were still summing to zero, this refusal could never
// fire: head >= 0 holds for every head. So a passing test here means the
// confirmed side really is non-zero.
func TestTronObservationRefusesAHeadBalanceBelowTheLedger(t *testing.T) {
	fixture := seedTronObservationFixture(t)
	store, err := evmsweep.NewStore(fixture.db, tronObservationPolicySet(t))
	if err != nil {
		t.Fatal(err)
	}
	below := new(big.Int).Sub(fixture.credited, big.NewInt(1))
	network, err := evmsweep.NewTronObservationNetwork(
		fixture.blockchainID, "0x2b6653dc", "tron-sweep-grpc",
		tronObservationNode{head: below},
	)
	if err != nil {
		t.Fatal(err)
	}

	if _, _, err := store.ObserveTronNativeBalance(
		t.Context(), fixture.itemID, network,
	); err == nil {
		t.Fatal("a head balance below the confirmed ledger balance was accepted")
	} else if !strings.Contains(err.Error(), "below the confirmed") {
		t.Fatalf("refused for an unrelated reason: %v", err)
	}
}

// TestTronPlanningEnrolsBase58AddressCandidates proves the planner's candidate
// query accepts Tron addresses.
//
// AdvancePlanningPage filters candidates on profile.AddressPattern through
// profile.addressExpression. A fold there would match no deposit wallet at all,
// and a session with no items completes successfully having swept nothing --
// which is indistinguishable from a network with no deposits.
func TestTronPlanningEnrolsBase58AddressCandidates(t *testing.T) {
	fixture := seedTronObservationFixture(t)

	var row struct {
		SourceAddress  string `gorm:"column:source_address"`
		DerivationPath string `gorm:"column:derivation_path"`
		Status         string `gorm:"column:status"`
	}
	if err := fixture.db.Raw(`
		SELECT source_address, derivation_path, status
		  FROM evm_sweep_items WHERE id = ?
	`, fixture.itemID).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.SourceAddress != fixture.deposit {
		t.Fatalf("enrolled source = %q, want the exact base58check %q",
			row.SourceAddress, fixture.deposit)
	}
	// Not folded on the way in. A lowercased base58check address is not an
	// address, and every later comparison against it would match nothing.
	if row.SourceAddress == strings.ToLower(row.SourceAddress) {
		t.Fatalf("the enrolled address was case-folded: %q", row.SourceAddress)
	}
	if row.DerivationPath != "m/44'/195'/0'/0/1" {
		t.Fatalf("derivation path = %q, want coin type 195", row.DerivationPath)
	}
	if row.Status != "queued" {
		t.Fatalf("item status = %q, want queued", row.Status)
	}
}

// TestTronObservationRowsRefuseAnEVMSpelledBlockHash pins migration 25's Tron
// arm from both sides: the observation the lane writes carries the block hash
// as the scanner stores it (bare lowercase hex), and a copy of that row spelled
// EVM-style is refused by the CHECK's own name, not by a neighbour.
func TestTronObservationRowsRefuseAnEVMSpelledBlockHash(t *testing.T) {
	fixture := seedTronObservationFixture(t)
	store, err := evmsweep.NewStore(fixture.db, tronObservationPolicySet(t))
	if err != nil {
		t.Fatal(err)
	}
	network, err := evmsweep.NewTronObservationNetwork(
		fixture.blockchainID, "0x2b6653dc", "tron-sweep-grpc",
		tronObservationNode{head: fixture.credited},
	)
	if err != nil {
		t.Fatal(err)
	}
	observation, _, err := store.ObserveTronNativeBalance(t.Context(), fixture.itemID, network)
	if err != nil {
		t.Fatalf("ObserveTronNativeBalance(): %v", err)
	}
	if observation.BlockHash != strings.Repeat("ab", 32) {
		t.Fatalf("stored block hash = %q, want the bare spelling the scanner writes",
			observation.BlockHash)
	}

	err = fixture.db.Exec(`
		INSERT INTO evm_sweep_balance_observations (
			id, evm_sweep_item_id, blockchain_id, checkpoint_id, checkpoint_version,
			confirmation_policy_id, confirmation_policy_version, block_id,
			block_position, block_hash, source_address, eip155_chain_id, provider,
			confirmed_effects_balance_atomic, node_balance_atomic, observed_at
		)
		SELECT ?, evm_sweep_item_id, blockchain_id, checkpoint_id, checkpoint_version,
		       confirmation_policy_id, confirmation_policy_version, block_id,
		       block_position, '0x' || block_hash, source_address, eip155_chain_id, provider,
		       confirmed_effects_balance_atomic, node_balance_atomic, observed_at
		  FROM evm_sweep_balance_observations
		 WHERE id = ?`, uuid.New(), observation.ID).Error
	if err == nil {
		t.Fatal("an EVM-spelled block hash was accepted on a Tron observation")
	}
	if !strings.Contains(err.Error(), "evm_sweep_balance_observations_block_hash_check") {
		t.Fatalf("refused for an unrelated reason: %v", err)
	}
}
