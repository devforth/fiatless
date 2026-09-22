package chains

import (
	"context"
	"fiatless/pkg/wallet"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/evm/provisioning"
	chainprovisioning "fiatless/internal/chainsync/provisioning"
	"fiatless/internal/config"
	"fiatless/internal/evmoutbound"
	"fiatless/internal/evmsweep"
	"fiatless/internal/models"
	"fiatless/internal/ops"
	"fiatless/internal/tasks"
	"fiatless/internal/testutil"
	eth_client "fiatless/pkg/blockchains/ethereum/utils/client"
	"fiatless/pkg/registry"
	keywallet "fiatless/pkg/wallet"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const evmSweepCompositionChainID int64 = 137

// evmSweepCompositionFixture builds the chain exactly as a fresh testnet
// deployment does: the REAL canonical seeder provisions the network, and nothing
// else touches the sweep admission column.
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

	// A restricted client that never dials. buildSweepWorker only binds it.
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
			Mode:             mode,
			CanonicalEnabled: true,
			Sweep:            validEVMSweepConfig(),
		},
		deps:     Deps{DB: db},
		registry: chainRegistry,
		// Exactly the shape addDynamic leaves behind: provenance without the
		// resolved secret, plus the sweep resolver it composed while that secret
		// was in scope. Handing the composition a mnemonic instead would be a
		// state production cannot produce, and the lane would pass here while
		// failing on a real dynamic network.
		dynamicRuntime: map[int64]dynamicEVMRuntime{
			evmSweepCompositionChainID: {
				blockchainID: blockchainID, chainID: evmSweepCompositionChainID,
				provider: "evm-sweep-composition", nativeDecimals: 18, slip44: 60,
			},
		},
		dynamicSweepResolver: map[int64]*registryEVMSweepSourceSignerResolver{
			evmSweepCompositionChainID: dynamicSweepResolverForTest(t, manager),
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

// enterEVMNativeSweepPolicy enters a native sweep policy through the real door.
func enterEVMNativeSweepPolicy(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) uuid.UUID {
	t.Helper()
	assetID := chainprovisioning.DeriveCanonicalAssetID(blockchainID, "native")
	if _, err := ops.SetSweepPolicy(context.Background(), db, ops.SetSweepPolicyRequest{
		ChainAssetID: assetID, MinimumSweepAmount: "0.01", RetainAmount: "0",
		Operator: "composition-test-operator", Reason: "sweep lane acceptance",
	}, evmsweep.ValidateEnteredPolicy); err != nil {
		t.Fatalf("enter the native sweep policy: %v", err)
	}
	return assetID
}

func evmSweepAdmittedAssets(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) int64 {
	t.Helper()
	var admitted int64
	if err := db.Raw(`
		SELECT count(*) FROM chain_asset_states
		 WHERE blockchain_id = ? AND state = 'active' AND sweep_enabled
	`, blockchainID).Scan(&admitted).Error; err != nil {
		t.Fatal(err)
	}
	return admitted
}

// TestEVMSweepLaneStartsOnAFreshDeployment: seeding opens nothing; an operator's
// policy is what gives the lane something to plan.
func TestEVMSweepLaneStartsOnAFreshDeployment(t *testing.T) {
	chain, db, blockchainID := evmSweepCompositionFixture(t, config.ModeTestnet)

	if admitted := evmSweepAdmittedAssets(t, db, blockchainID); admitted != 0 {
		t.Fatalf("canonical seeding admitted %d sweepable assets; the fixture no "+
			"longer proves the operator's policy is what opens the gate", admitted)
	}
	enterEVMNativeSweepPolicy(t, db, blockchainID)

	worker, _, err := chain.buildSweepWorker(
		context.Background(), evmSweepCompositionFeePolicies())
	if err != nil {
		t.Fatalf("a fresh testnet deployment could not compose the sweep lane: %v", err)
	}
	if worker == nil {
		t.Fatal("EVM_SWEEP_ENABLED=true composed no sweep worker")
	}
	if admitted := evmSweepAdmittedAssets(t, db, blockchainID); admitted != 1 {
		t.Fatalf("sweepable assets after composition = %d, want the 1 the policy granted",
			admitted)
	}
	// Composition reads the policy it will plan with, and it is the one entered.
	if keys := chain.sweepAssetKeys[blockchainID]; len(keys) != 1 || keys[0] != "native" {
		t.Fatalf("the composed lane plans %v, want exactly the entered native policy", keys)
	}

	// The lane must also be schedulable: ValidateTasks refuses any set it does
	// not name, so a loop missing from either side stops the whole chain.
	chain.sweepWorker = worker
	emitted := worker.Tasks(chain.sweepTaskConfig())
	sweepNames := worker.TaskNames(chain.sweepTaskConfig())
	if len(emitted) != len(sweepNames) {
		t.Fatalf("sweep tasks = %d, want %d", len(emitted), len(sweepNames))
	}
	provided := append([]tasks.Task{
		{Name: "canonical-evm-live-" + blockchainID.String()},
		{Name: "canonical-evm-confirmation-" + blockchainID.String()},
		{Name: "canonical-evm-watchdog-" + blockchainID.String()},
		{Name: "canonical-evm-history-backfill"},
	}, emitted...)
	if err := validateCanonicalEVMTasks(
		[]uuid.UUID{blockchainID}, false, sweepNames, provided); err != nil {
		t.Fatalf("the composed sweep schedule is not accepted: %v", err)
	}
}

// TestEVMSweepMainnetComposesAfterOperatorAdmission is the positive half, and
// the one that proves the refusal above is escapable.
//
// It opens the gate through the REAL audited path — ops.EnableAsset, then
// ops.SetSweepPolicy, what the console's policy door runs — rather than by
// writing the column directly.
//
// It also proves the admission is exact: the operator admits the one asset the
// policy set names, and that is what composes. It does NOT claim mainnet runs
// the lane — refuseMainnetEVMConsolidation refuses a mainnet start before
// Provision reaches here, and will until R4.
func TestEVMSweepMainnetComposesAfterOperatorAdmission(t *testing.T) {
	chain, db, blockchainID := evmSweepCompositionFixture(t, config.ModeMainnet)
	assetID := operatorEnableEVMSweepAsset(t, db, blockchainID)

	if admitted := evmSweepAdmittedAssets(t, db, blockchainID); admitted != 1 {
		t.Fatalf("the operator command admitted %d sweepable assets, want 1", admitted)
	}
	worker, _, err := chain.buildSweepWorker(
		context.Background(), evmSweepCompositionFeePolicies())
	if err != nil {
		t.Fatalf("mainnet refused a lane over an operator-admitted asset: %v", err)
	}
	if worker == nil {
		t.Fatal("an operator-admitted mainnet asset composed no sweep worker")
	}

	// The audit row is the point of routing this through ops at all: a mainnet
	// money path must name who opened it and why.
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
	// And the sweep decision is its own audited act, naming who set the
	// threshold -- the one that decides money moves.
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

// operatorEnableEVMSweepAsset rewinds the native asset to admitted, then enables
// it and enters its sweep policy, as a mainnet operator would.
func operatorEnableEVMSweepAsset(
	t *testing.T, db *gorm.DB, blockchainID uuid.UUID,
) uuid.UUID {
	t.Helper()
	assetID := chainprovisioning.DeriveCanonicalAssetID(blockchainID, "native")
	if err := db.Exec(`
		UPDATE chain_asset_states
		   SET state = 'pending_validation', reason_code = 'awaiting_validation',
		       deposit_enabled = FALSE, withdraw_enabled = FALSE,
		       sweep_enabled = FALSE, updated_at = clock_timestamp()
		 WHERE chain_asset_id = ? AND blockchain_id = ?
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
		t.Fatalf("fiatless enable-asset failed: %v", err)
	}
	if result.AuditEventID == uuid.Nil {
		t.Fatal("the enable wrote no audit event")
	}
	// The sweep capability is not a flag on the enable any more: it arrives with
	// the threshold, through the sweep policy.
	enterEVMNativeSweepPolicy(t, db, blockchainID)
	return assetID
}

// operatorEnableUnpolicedEVMToken lists an ERC-20 and grants it the sweep
// capability by hand, with no policy. Returns its asset key.
func operatorEnableUnpolicedEVMToken(
	t *testing.T, db *gorm.DB, blockchainID uuid.UUID, contract string,
) string {
	t.Helper()
	var native struct {
		CoinID uuid.UUID `gorm:"column:coin_id"`
	}
	if err := db.Raw(`
		SELECT coin_id FROM chain_assets
		 WHERE blockchain_id = ? AND standard = 'native'
	`, blockchainID).Scan(&native).Error; err != nil {
		t.Fatalf("read the network's ledger coin: %v", err)
	}
	admitted, err := ops.AdmitAsset(context.Background(), db, ops.AdmitAssetRequest{
		BlockchainID: blockchainID, Standard: models.AssetStandardEVMERC20,
		Contract: contract, Decimals: 6, Coin: native.CoinID.String(),
		Operator: "listing@example.com", Reason: "merchant requested this token",
	})
	if err != nil {
		t.Fatalf("fiatless admit-asset failed: %v", err)
	}
	if _, err := ops.EnableAsset(context.Background(), db, ops.EnableAssetRequest{
		BlockchainID: blockchainID, ChainAssetID: admitted.ChainAssetID,
		Deposit:  true,
		Operator: "composition-test-operator", Reason: "listed for deposits",
		VerificationSource: "test",
	}); err != nil {
		t.Fatalf("fiatless enable-asset failed: %v", err)
	}
	// By hand: no operator door grants the capability without a policy.
	if err := db.Exec(`
		UPDATE chain_asset_states SET sweep_enabled = TRUE, updated_at = clock_timestamp()
		 WHERE chain_asset_id = ?`, admitted.ChainAssetID).Error; err != nil {
		t.Fatalf("grant the capability by hand: %v", err)
	}
	var admittedKey struct {
		AssetKey string `gorm:"column:asset_key"`
	}
	if err := db.Raw(`SELECT asset_key FROM chain_assets WHERE id = ?`,
		admitted.ChainAssetID).Scan(&admittedKey).Error; err != nil {
		t.Fatalf("read the admitted asset key: %v", err)
	}
	if admittedKey.AssetKey == "" {
		t.Fatal("the admission derived no asset key")
	}
	return admittedKey.AssetKey
}

// TestEVMSweepRefusesASweepEnabledAssetNoPolicyNames: a capability with no
// policy stops composition, or the API advertises a sweep that never runs.
func TestEVMSweepRefusesASweepEnabledAssetNoPolicyNames(t *testing.T) {
	const unpolicedContract = "0x00000000000000000000000000000000000000BE"

	chain, db, blockchainID := evmSweepCompositionFixture(t, config.ModeTestnet)
	// Without the native policy the token refusal would come for another reason.
	operatorEnableEVMSweepAsset(t, db, blockchainID)
	assetKey := operatorEnableUnpolicedEVMToken(t, db, blockchainID, unpolicedContract)

	if admitted := evmSweepAdmittedAssets(t, db, blockchainID); admitted != 2 {
		t.Fatalf("sweep-enabled assets = %d, want 2 (the policied native plus the "+
			"unpoliced token); the fixture no longer reproduces the case", admitted)
	}

	worker, _, err := chain.buildSweepWorker(
		context.Background(), evmSweepCompositionFeePolicies())
	if err == nil {
		t.Fatal("a sweep-enabled asset with no policy composed a lane, so the API " +
			"would advertise consolidation the planner cannot perform")
	}
	if worker != nil {
		t.Fatal("a refused composition returned a worker")
	}
	for _, want := range []string{assetKey, "no sweep policy", "operator console"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal %q does not say %q, so an operator cannot act on it", err, want)
		}
	}
}

// TestEVMSweepRequiresAFeePolicy proves the lane refuses rather than composing a
// planner that cannot bound its gas spend. The sweep planner prices transfers
// with the outbound fee model, so an unconfigured chain has no ceiling at all.
func TestEVMSweepRequiresAFeePolicy(t *testing.T) {
	chain, _, _ := evmSweepCompositionFixture(t, config.ModeTestnet)

	_, _, err := chain.buildSweepWorker(context.Background(), nil)
	if err == nil {
		t.Fatal("a sweep lane composed with no fee policy")
	}
	if !strings.Contains(err.Error(), "EVM_OUTBOUND_POLICIES_JSON") {
		t.Fatalf("refused with %q, which does not name the setting to change", err)
	}
}

// TestEVMSweepDisabledComposesNothing keeps the default off. A money path that
// switched itself on by being present is the failure this project fails closed
// against everywhere else.
func TestEVMSweepDisabledComposesNothing(t *testing.T) {
	chain, db, blockchainID := evmSweepCompositionFixture(t, config.ModeTestnet)
	chain.cfg.Sweep = evmSweepConfig{PollInterval: 30 * time.Second}

	worker, _, err := chain.buildSweepWorker(
		context.Background(), evmSweepCompositionFeePolicies())
	if err != nil {
		t.Fatalf("disabled sweeping must compose cleanly, got %v", err)
	}
	if worker != nil {
		t.Fatal("EVM_SWEEP_ENABLED unset composed a sweep worker")
	}
	if admitted := evmSweepAdmittedAssets(t, db, blockchainID); admitted != 0 {
		t.Fatalf("disabled sweeping admitted %d assets", admitted)
	}
}

// dynamicSweepResolverForTest composes the resolver the same way addDynamic
// does, from the same manager and generator, so the fixture holds what
// production holds rather than what would be convenient.
func dynamicSweepResolverForTest(
	t *testing.T, manager registry.EVMWalletManager,
) *registryEVMSweepSourceSignerResolver {
	t.Helper()
	resolver, err := newRegistryEVMSweepSourceSignerResolver(
		manager, wallet.NewBIP44KeyGenerator(dynamicTestMnemonic, ""),
		evmSweepCompositionChainID, 60)
	if err != nil {
		t.Fatalf("compose the dynamic sweep resolver: %v", err)
	}
	return resolver
}

// TestOneUnreadyNetworkDoesNotSuppressTheOthers.
//
// buildSweepWorker used to return an error when any single chain could not
// compose, which suppressed the sweep worker for EVERY wired EVM network — so
// one misconfigured dynamic chain took Ethereum and BSC's consolidation down
// with it, and their treasuries stopped being refilled.
//
// The second half matters as much: if NOTHING composes, the worker must be
// refused rather than returned empty. A sweep worker with no networks runs its
// full schedule, consolidates nothing, and reports success.
func TestOneUnreadyNetworkDoesNotSuppressTheOthers(t *testing.T) {
	chain, _, readyID := evmSweepCompositionFixture(t, config.ModeTestnet)

	// A second chain the registry knows about and nothing else does: no node
	// client, no fee policy, no signer.
	const unreadyChainID int64 = 999
	unreadyManager := &evmSweepResolverManager{blockchainID: uuid.New()}
	if err := chain.registry.RegisterEVMManager(unreadyChainID, unreadyManager); err != nil {
		t.Fatalf("register the unready manager: %v", err)
	}

	worker, sweeping, err := chain.buildSweepWorker(t.Context(), evmSweepCompositionFeePolicies())
	if err != nil {
		t.Fatalf("one unready network suppressed the whole sweep lane: %v", err)
	}
	if worker == nil {
		t.Fatal("no sweep worker composed although a ready network existed")
	}

	// The surviving set is what the public capability is published from. Before
	// it existed the capability read `c.sweepWorker != nil` for every network in
	// the bundle, so the skipped chain — the one whose lane does not exist —
	// advertised consolidation while its deposits accumulated unswept. The
	// asymmetry was invisible: the lane's own selectors never name that network,
	// so nothing failed and nothing logged.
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

	// And with the ready network's node removed, nothing can compose — which
	// must be a refusal, not an empty worker.
	delete(chain.canonicalRPC, evmSweepCompositionChainID)
	if _, _, err := chain.buildSweepWorker(
		t.Context(), evmSweepCompositionFeePolicies()); err == nil {
		t.Fatal("a sweep worker with no networks was composed instead of refused")
	}
}
