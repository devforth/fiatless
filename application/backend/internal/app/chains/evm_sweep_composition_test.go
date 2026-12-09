package chains

import (
	"context"
	"github.com/devforth/fiatless/application/backend/pkg/wallet"
	"math/big"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/provisioning"
	chainprovisioning "github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/evmoutbound"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/sweeps"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	eth_client "github.com/devforth/fiatless/application/backend/pkg/blockchains/ethereum/utils/client"
	"github.com/devforth/fiatless/application/backend/pkg/registry"
	keywallet "github.com/devforth/fiatless/application/backend/pkg/wallet"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const evmSweepCompositionChainID int64 = 137

func evmSweepCompositionFixture(t *testing.T, mode config.Mode) (*evmChain, *gorm.DB, uuid.UUID) {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	blockchainID := seedDynamicBindingNetwork(t, db, evmSweepCompositionChainID)
	if err := provisioning.SeedEVMCanonical(
		context.Background(), db, []provisioning.Network{{
			BlockchainID: blockchainID, ChainID: evmSweepCompositionChainID,
			NativeDecimals: 18, RequiredConfirmations: 12,
		}}, "evm-sweep-composition-test"); err != nil {
		t.Fatalf("seed canonical EVM config: %v", err)
	}

	// A restricted client that never dials. buildSweepLane only binds it.
	node, err := eth_client.NewRestrictedEthereumClient("http://127.0.0.1:1", 10, true)
	if err != nil {
		t.Fatalf("build node client: %v", err)
	}
	t.Cleanup(node.Close)

	generator := keywallet.NewBIP44KeyGenerator(dynamicTestMnemonic, "")
	manager := &evmSweepResolverManager{
		blockchainID: blockchainID,
		wallet:       evmSweepResolverDerivedWallet(t, generator, 60, 0),
	}
	chainRegistry := registry.NewRegistry()
	if err := chainRegistry.RegisterEVMManager(
		evmSweepCompositionChainID, manager); err != nil {
		t.Fatalf("register EVM manager: %v", err)
	}

	chain := &evmChain{
		cfg: evmConfig{
			Mode:  mode,
			Sweep: evmSweepConfig{},
		},
		// Provision sets it from the bundle before it composes the lanes.
		sweepReorgDepth: 64,
		deps:            Deps{DB: db},
		registry:        chainRegistry,
		// The shape addDynamic leaves: no secret, only the resolver composed while it was in scope.
		dynamicRuntime: map[int64]dynamicEVMRuntime{
			evmSweepCompositionChainID: {
				blockchainID: blockchainID, chainID: evmSweepCompositionChainID,
				provider: "evm-sweep-composition", nativeDecimals: 18, slip44: 60,
			},
		},
		dynamicDepositKeys: map[int64]*evmoutbound.DepositKeys{
			evmSweepCompositionChainID: dynamicDepositKeysForTest(t, manager),
		},
		canonicalRPC: map[int64]*eth_client.EthereumClient{
			evmSweepCompositionChainID: node,
		},
	}
	return chain, db, blockchainID
}

func evmSweepCompositionFeePolicies() map[int64]evmoutbound.NetworkPolicy {
	return map[int64]evmoutbound.NetworkPolicy{
		evmSweepCompositionChainID: {
			GasHeadroomBPS: 10_000, BaseFeeHeadroomBPS: 10_000,
			SlowFeeMultiplierBPS: 10_000, NormalFeeMultiplierBPS: 10_000,
			FastFeeMultiplierBPS: 10_000, MaximumGasLimit: 100_000,
			MaximumFeePerGasAtomic: big.NewInt(1_000),
			MaximumTotalFeeAtomic:  big.NewInt(100_000_000),
		},
	}
}

func enterEVMNativeSweepPolicy(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) uuid.UUID {
	t.Helper()
	assetID := chainprovisioning.DeriveCanonicalAssetID(blockchainID, "native")
	if _, err := ops.SetSweepPolicy(context.Background(), db, ops.SetSweepPolicyRequest{
		ChainAssetID: assetID, MinimumSweepAmount: "0.01", RetainAmount: "0",
		Operator: "composition-test-operator", Reason: "sweep lane acceptance",
	}, sweeps.ValidateEnteredPolicy); err != nil {
		t.Fatalf("enter the native sweep policy: %v", err)
	}
	return assetID
}

func evmSweepAdmittedAssets(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) int64 {
	t.Helper()
	var admitted int64
	if err := db.Raw(`
		SELECT count(*) FROM chain_assets AS asset
		  JOIN chain_sweep_policies AS policy ON policy.chain_asset_id = asset.id AND policy.enabled
		 WHERE asset.blockchain_id = ? AND asset.state = 'active'
	`, blockchainID).Scan(&admitted).Error; err != nil {
		t.Fatal(err)
	}
	return admitted
}

func TestEVMSweepLaneStartsOnAFreshDeployment(t *testing.T) {
	t.Parallel()
	chain, db, blockchainID := evmSweepCompositionFixture(t, config.ModeTestnet)

	if admitted := evmSweepAdmittedAssets(t, db, blockchainID); admitted != 0 {
		t.Fatalf("canonical seeding admitted %d sweepable assets; the fixture no "+
			"longer proves the operator's policy is what opens the gate", admitted)
	}
	enterEVMNativeSweepPolicy(t, db, blockchainID)

	worker, planner, _, err := chain.buildSweepLane(
		context.Background(), evmSweepCompositionFeePolicies())
	if err != nil {
		t.Fatalf("a fresh testnet deployment could not compose the sweep lane: %v", err)
	}
	if worker == nil {
		t.Fatal("EVM composed no sweep worker")
	}
	if admitted := evmSweepAdmittedAssets(t, db, blockchainID); admitted != 1 {
		t.Fatalf("sweepable assets after composition = %d, want the 1 the policy granted",
			admitted)
	}
	if keys := chain.sweepAssetKeys[blockchainID](); len(keys) != 1 || keys[0] != "native" {
		t.Fatalf("the composed lane plans %v, want exactly the entered native policy", keys)
	}

	chain.sweepWorker, chain.sweepPlanner = worker, planner
	emitted := chain.sweepTasks()
	sweepNames := outbound.TaskNames(emitted)
	if len(emitted) != len(sweepNames) {
		t.Fatalf("sweep tasks = %d, want %d", len(emitted), len(sweepNames))
	}
	provided := append([]tasks.Task{
		{Name: "canonical-evm-live-" + blockchainID.String()},
		{Name: "canonical-evm-confirmation-" + blockchainID.String()},
		{Name: "canonical-evm-watchdog-" + blockchainID.String()},
		{Name: "canonical-evm-custody-evaluation-" + blockchainID.String()},
		{Name: "canonical-evm-retention-" + blockchainID.String()},
		{Name: "canonical-evm-treasury-custody-" + blockchainID.String()},
		{Name: "deposit-reconciliation-" + blockchainID.String()},
		{Name: "canonical-evm-history-backfill"},
	}, emitted...)
	if err := validateCanonicalEVMTasks(
		[]uuid.UUID{blockchainID}, false, sweepNames, provided); err != nil {
		t.Fatalf("the composed sweep schedule is not accepted: %v", err)
	}
}

// Scope: the operator's admission; TestMainnetComposesThePilotMoneyLanes composes the whole mainnet chain.
func TestEVMSweepMainnetComposesAfterOperatorAdmission(t *testing.T) {
	t.Parallel()
	chain, db, blockchainID := evmSweepCompositionFixture(t, config.ModeMainnet)
	assetID := operatorEnableEVMSweepAsset(t, db, blockchainID)

	if admitted := evmSweepAdmittedAssets(t, db, blockchainID); admitted != 1 {
		t.Fatalf("the operator command admitted %d sweepable assets, want 1", admitted)
	}
	worker, _, _, err := chain.buildSweepLane(
		context.Background(), evmSweepCompositionFeePolicies())
	if err != nil {
		t.Fatalf("mainnet refused a lane over an operator-admitted asset: %v", err)
	}
	if worker == nil {
		t.Fatal("an operator-admitted mainnet asset composed no sweep worker")
	}

	var audited int64
	if err := db.Raw(`
		SELECT count(*) FROM audit_events
		 WHERE action = 'chain_asset.enable' AND target_id = ?
	`, assetID.String()).Scan(&audited).Error; err != nil {
		t.Fatal(err)
	}
	if audited != 1 {
		t.Fatalf("audit rows for the enable = %d, want 1", audited)
	}
	if err := db.Raw(`
		SELECT count(*) FROM audit_events
		 WHERE action = 'chain_asset.sweep_policy' AND target_id = ?
	`, assetID.String()).Scan(&audited).Error; err != nil {
		t.Fatal(err)
	}
	if audited != 1 {
		t.Fatalf("audit rows for the sweep policy = %d, want 1", audited)
	}
}

func operatorEnableEVMSweepAsset(
	t *testing.T, db *gorm.DB, blockchainID uuid.UUID,
) uuid.UUID {
	t.Helper()
	assetID := chainprovisioning.DeriveCanonicalAssetID(blockchainID, "native")
	if err := db.Exec(`
		UPDATE chain_assets
		   SET state = 'pending_validation', reason_code = 'awaiting_validation',
		       deposit_enabled = FALSE, withdraw_enabled = FALSE, updated_at = clock_timestamp()
		 WHERE id = ? AND blockchain_id = ?
	`, assetID, blockchainID).Error; err != nil {
		t.Fatalf("rewind the asset to its admitted state: %v", err)
	}
	// EnableAsset verifies against a position this deployment has actually read.
	if err := db.Exec(`
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, allowlist_revision
		) VALUES (?, ?, 'evm:canonical', 128, 1)
	`, uuid.New(), blockchainID).Error; err != nil {
		t.Fatalf("seed the verification checkpoint: %v", err)
	}
	result, err := ops.EnableAsset(context.Background(), db, ops.EnableAssetRequest{
		BlockchainID: blockchainID, ChainAssetID: assetID,
		Deposit:  true,
		Operator: "composition-test-operator", Reason: "sweep lane acceptance",
		VerificationSource: "test",
	})
	if err != nil {
		t.Fatalf("fiatless EnableAsset failed: %v", err)
	}
	if result.AuditEventID == uuid.Nil {
		t.Fatal("the enable wrote no audit event")
	}
	enterEVMNativeSweepPolicy(t, db, blockchainID)
	return assetID
}

func TestEVMSweepRequiresAFeePolicy(t *testing.T) {
	t.Parallel()
	chain, _, _ := evmSweepCompositionFixture(t, config.ModeTestnet)

	worker, _, _, err := chain.buildSweepLane(context.Background(), nil)
	if err != nil || worker != nil {
		t.Fatalf("a sweep lane with no fee policy = %v, %v; want none, and no refusal", worker != nil, err)
	}
	if skipped := chain.SkippedSweeps(); len(skipped) != 1 || !strings.Contains(skipped[0], "no fee policy") {
		t.Fatalf("skipped %q, which does not say why", skipped)
	}
}

func dynamicDepositKeysForTest(t *testing.T, manager registry.EVMWalletManager) *evmoutbound.DepositKeys {
	t.Helper()
	keys, err := evmoutbound.NewDepositKeys(manager, wallet.NewBIP44KeyGenerator(dynamicTestMnemonic, ""), 60)
	if err != nil {
		t.Fatalf("compose the dynamic deposit keys: %v", err)
	}
	return keys
}

func TestOneUnreadyNetworkDoesNotSuppressTheOthers(t *testing.T) {
	t.Parallel()
	chain, _, readyID := evmSweepCompositionFixture(t, config.ModeTestnet)

	const unreadyChainID int64 = 999
	unreadyManager := &evmSweepResolverManager{blockchainID: uuid.New()}
	if err := chain.registry.RegisterEVMManager(unreadyChainID, unreadyManager); err != nil {
		t.Fatalf("register the unready manager: %v", err)
	}

	worker, _, sweeping, err := chain.buildSweepLane(t.Context(), evmSweepCompositionFeePolicies())
	if err != nil {
		t.Fatalf("one unready network suppressed the whole sweep lane: %v", err)
	}
	if worker == nil {
		t.Fatal("no sweep worker composed although a ready network existed")
	}

	if _, ok := sweeping[readyID]; !ok {
		t.Fatalf("the network that composed a lane is missing from the sweep set %v", sweeping)
	}
	if _, ok := sweeping[unreadyManager.blockchainID]; ok {
		t.Fatal("a skipped network is advertised as sweeping; its deposits would " +
			"accumulate while the API says they are being consolidated")
	}
	if len(sweeping) != 1 {
		t.Fatalf("sweep networks = %d, want exactly the one that composed", len(sweeping))
	}
	if skipped := chain.SkippedSweeps(); len(skipped) != 1 || skipped[0] != "network eip155:999: no raw node client" {
		t.Fatalf("skipped sweeps = %q, want the unready network and why", skipped)
	}

	delete(chain.canonicalRPC, evmSweepCompositionChainID)
	delete(chain.canonicalRPC, evmSweepCompositionChainID)
	worker, _, sweeping, err = chain.buildSweepLane(t.Context(), evmSweepCompositionFeePolicies())
	if err != nil || worker != nil || len(sweeping) != 0 {
		t.Fatalf("no network composing its lane = worker %v, networks %v, %v; want no sweep lane and no refusal",
			worker != nil, sweeping, err)
	}
	if skipped := chain.SkippedSweeps(); len(skipped) != 2 {
		t.Fatalf("skipped sweeps = %q, want both networks and why", skipped)
	}
}

// A broken newest fee policy prices nothing: never an older revision nor the compiled default. With every network's
// policy broken, every network skips its payouts and sweeps, and the chain still takes deposits, naming each skip.
func TestAnEVMChainWhoseEveryFeePolicyIsBrokenStillTakesDeposits(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	sepolia := constants.GetEthereumBlockchainID(models.EthereumTestnetSepolia)
	bsc := constants.GetBSCBlockchainID(models.BSCTestnet)
	valid, _ := evmoutbound.DefaultPolicy(evmSepoliaChainID)
	if _, err := evmoutbound.WritePolicyRevision(db, sepolia, 0, valid, "test", "the first revision"); err != nil {
		t.Fatalf("write Sepolia's first revision: %v", err)
	}
	plantBrokenFeePolicy(t, db, sepolia, 2)
	plantBrokenFeePolicy(t, db, bsc, 1)
	chain, err := provisionEVMChain(t, db, evmCompositionNode(t), map[string]string{
		"BSC_WALLET_MNEMONIC":  dynamicTestMnemonic,
		"BSC_NODE_URL":         evmCompositionNodeFor(t, evmBSCTestnetChainID),
		"BSC_RPS":              "50",
		"EVM_OUTBOUND_ENABLED": "true",
	})
	if err != nil {
		t.Fatalf("every network's broken fee policy left the EVM chain out: %v", err)
	}
	if chain.sweepWorker != nil || len(chain.sweepNetworkIDs) != 0 {
		t.Fatal("a sweep lane composed with no network priced")
	}
	if chain.withdrawalWorker != nil {
		t.Fatalf("a payout lane composed with no network priced: %v", chain.withdrawalWorker.PayoutCeilings())
	}
	names := taskNames(chain)
	requireNoTask(t, names, "sweep")
	requireNoTask(t, names, "withdrawal")
	for _, networkID := range []uuid.UUID{sepolia, bsc} {
		requireTask(t, names, "canonical-evm-live-"+networkID.String())
	}
	if err := chain.ValidateTasks(chain.Tasks()); err != nil {
		t.Fatalf("the schedule without money lanes failed its own coverage check: %v", err)
	}
	skipped := chain.SkippedSweeps()
	if len(skipped) != 2 {
		t.Fatalf("skipped sweeps = %q, want both networks", skipped)
	}
	for _, skip := range skipped {
		if !strings.Contains(skip, "is invalid") || !strings.Contains(skip, "network page") {
			t.Fatalf("the skip %q does not say why and what to do", skip)
		}
	}
	for _, capability := range chain.PublicAssetCapabilities() {
		if !capability.DepositEnabled || capability.SweepEnabled || capability.WithdrawalEnabled {
			t.Fatalf("capability %+v, want deposits on and no payout or consolidation advertised", capability)
		}
	}
}
