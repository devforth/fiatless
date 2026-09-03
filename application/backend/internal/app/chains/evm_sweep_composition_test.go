package chains

import (
	"context"
	"errors"
	"fiatless/pkg/wallet"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/evm/provisioning"
	chainprovisioning "fiatless/internal/chainsync/provisioning"
	"fiatless/internal/config"
	"fiatless/internal/evmoutbound"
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
			Sweep: validEVMSweepConfig(
				"[" + validEVMSweepPolicyJSON(evmSweepCompositionChainID, "native") + "]"),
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

// TestEVMSweepLaneStartsOnAFreshDeployment is the positive proof the whole lane
// exists for: a deployment that sets EVM_SWEEP_ENABLED gets a worker whose
// selectors can actually match something.
//
// The gate it guards is chain_asset_states.sweep_enabled. Every sweep selector
// requires it, it defaults false, migration 13 forced every EIP-155 asset back
// to false, and the canonical seeder deliberately does not set it — so before
// this composition wrote it, the lane would have started, reported healthy and
// consolidated nothing forever. The assertion that it is FALSE straight after
// seeding is what keeps this test honest: without it the test would still pass
// if the admission were deleted.
func TestEVMSweepLaneStartsOnAFreshDeployment(t *testing.T) {
	chain, db, blockchainID := evmSweepCompositionFixture(t, config.ModeTestnet)

	if admitted := evmSweepAdmittedAssets(t, db, blockchainID); admitted != 0 {
		t.Fatalf("canonical seeding admitted %d sweepable assets; the fixture no "+
			"longer proves this composition is what opens the gate", admitted)
	}

	worker, _, err := chain.buildSweepWorker(
		context.Background(), evmSweepCompositionFeePolicies())
	if err != nil {
		t.Fatalf("a fresh testnet deployment could not compose the sweep lane: %v", err)
	}
	if worker == nil {
		t.Fatal("EVM_SWEEP_ENABLED=true composed no sweep worker")
	}
	if admitted := evmSweepAdmittedAssets(t, db, blockchainID); admitted != 1 {
		t.Fatalf("sweepable assets after composition = %d, want 1", admitted)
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

// TestEVMSweepMainnetRequiresProvisionedAdmission proves the admission write is
// testnet-only, so a mainnet deployment cannot enable a money path by setting an
// environment variable. Mainnet's asset rows are the audited operator step.
//
// The message is asserted as hard as the refusal. A gate that can only be opened
// by a command the error does not name is not a gate, it is a dead end — which
// is exactly what the previous version of this code was: it excluded mainnet
// from the only writer of sweep_enabled and left no other one.
func TestEVMSweepMainnetRequiresProvisionedAdmission(t *testing.T) {
	chain, db, blockchainID := evmSweepCompositionFixture(t, config.ModeMainnet)

	worker, _, err := chain.buildSweepWorker(
		context.Background(), evmSweepCompositionFeePolicies())
	if err == nil {
		t.Fatal("mainnet composed a sweep lane over unadmitted assets")
	}
	if worker != nil {
		t.Fatal("a refused mainnet composition returned a worker")
	}
	for _, want := range []string{
		"EVM_SWEEP_ENABLED", "fiatless enable-asset", "-sweep",
		blockchainID.String(),
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal %q does not name %q, so an operator cannot act on it",
				err, want)
		}
	}
	if admitted := evmSweepAdmittedAssets(t, db, blockchainID); admitted != 0 {
		t.Fatalf("mainnet admitted %d assets from an environment variable", admitted)
	}

	// And it costs the chain nothing else: deposits, ingestion and confirmation
	// keep running, because the operator can open this gate in one command
	// without a redeploy.
	resolved, resolvedNetworks, err := resolveEVMSweepWorker(
		chain.buildSweepWorker(context.Background(), evmSweepCompositionFeePolicies()))
	if err != nil {
		t.Fatalf("an unadmitted mainnet asset aborted the whole chain: %v", err)
	}
	if resolved != nil {
		t.Fatal("the downgraded composition still produced a sweep worker")
	}
	// And it advertises no network either: a surviving network set with no worker
	// would publish sweep capabilities for a lane that does not exist.
	if len(resolvedNetworks) != 0 {
		t.Fatalf("the downgraded composition kept %d sweep networks", len(resolvedNetworks))
	}
}

// TestEVMSweepMainnetComposesAfterOperatorAdmission is the positive half, and
// the one that proves the refusal above is escapable.
//
// It opens the gate through the REAL audited path — internal/ops EnableAsset,
// what `fiatless enable-asset -sweep` runs — rather than by writing the column
// directly. Writing it directly would prove only that composition reads a
// boolean; this proves the command the refusal names actually sets the column
// that composition reads, which is the whole claim.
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
}

// operatorEnableEVMSweepAsset performs the mainnet operator step: an inert
// admitted asset, activated with the sweep capability through internal/ops.
//
// The seeder leaves the native asset active because testnet auto-provisions it;
// mainnet never runs that seeder (Provision skips it), so the row this rewinds
// to — pending_validation with no capabilities — is the state admit-asset
// actually leaves behind.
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
		Deposit: true, Sweep: true,
		Operator: "composition-test-operator", Reason: "sweep lane acceptance",
		VerificationSource: "test",
	})
	if err != nil {
		t.Fatalf("fiatless enable-asset -sweep failed: %v", err)
	}
	if result.AuditEventID == uuid.Nil {
		t.Fatal("the enable wrote no audit event")
	}
	return assetID
}

// unadmittedEVMSweepAssetKey is a token an operator wrote into
// EVM_SWEEP_POLICIES_JSON and never admitted. There is no chain_assets row for
// it at all, which is what an unadmitted token actually looks like.
const unadmittedEVMSweepAssetKey = "erc20:0x000000000000000000000000000000000000dead"

// TestEVMSweepRefusesAPolicyAssetThatIsNotAdmitted pins the per-asset half of the
// admission gate (U0, docs/V1-DEFINITION-OF-DONE.md).
//
// Asking whether SOME asset on the network is sweepable answers a question
// nobody asked. The lane plans the assets the policy set names, so one unrelated
// admitted asset is enough to compose a worker, publish the sweep capability and
// claim sessions for an asset whose selectors can never match — a lane that
// reports success forever while consolidating nothing.
func TestEVMSweepRefusesAPolicyAssetThatIsNotAdmitted(t *testing.T) {
	// Mainnet: the operator admitted the native asset through the audited path
	// and the policy names only the token. The count-based gate saw one sweepable
	// asset and opened.
	t.Run("an unrelated admitted asset does not admit the policy asset", func(t *testing.T) {
		chain, db, blockchainID := evmSweepCompositionFixture(t, config.ModeMainnet)
		chain.cfg.Sweep = validEVMSweepConfig("[" + validEVMSweepPolicyJSON(
			evmSweepCompositionChainID, unadmittedEVMSweepAssetKey) + "]")
		operatorEnableEVMSweepAsset(t, db, blockchainID)
		if admitted := evmSweepAdmittedAssets(t, db, blockchainID); admitted != 1 {
			t.Fatalf("the fixture admitted %d assets; it no longer reproduces the "+
				"unrelated-asset case this test exists for", admitted)
		}

		worker, _, err := chain.buildSweepWorker(
			context.Background(), evmSweepCompositionFeePolicies())
		if err == nil {
			t.Fatal("an unadmitted policy asset composed a sweep lane")
		}
		if worker != nil {
			t.Fatal("a refused composition returned a worker")
		}
		if !strings.Contains(err.Error(), unadmittedEVMSweepAssetKey) {
			t.Fatalf("refusal %q does not name the asset that is not sweepable", err)
		}
	})

	// Testnet: composition writes the admission itself, and writes it only for
	// policy assets that exist and are active. The token has no row, so the
	// UPDATE matches nothing — and the native asset it did admit is exactly what
	// made the count-based gate pass.
	t.Run("admitting the other policy assets is not enough", func(t *testing.T) {
		chain, db, blockchainID := evmSweepCompositionFixture(t, config.ModeTestnet)
		chain.cfg.Sweep = validEVMSweepConfig("[" +
			validEVMSweepPolicyJSON(evmSweepCompositionChainID, "native") + "," +
			validEVMSweepPolicyJSON(
				evmSweepCompositionChainID, unadmittedEVMSweepAssetKey) + "]")

		worker, _, err := chain.buildSweepWorker(
			context.Background(), evmSweepCompositionFeePolicies())
		if err == nil {
			t.Fatal("an unadmitted policy asset composed a sweep lane")
		}
		if worker != nil {
			t.Fatal("a refused composition returned a worker")
		}
		if !strings.Contains(err.Error(), unadmittedEVMSweepAssetKey) {
			t.Fatalf("refusal %q does not name the asset that is not sweepable", err)
		}
		if admitted := evmSweepAdmittedAssets(t, db, blockchainID); admitted != 1 {
			t.Fatalf("sweepable assets = %d, want 1: the refusal must come from the "+
				"missing token, not from an admission that stopped working", admitted)
		}
	})
}

// operatorEnableUnpolicedEVMToken lists an ERC-20 through the audited operator
// path and turns its sweep gate on, which is the whole point: nothing here
// writes a column directly. It returns the asset key the admission derived.
//
// Call it AFTER operatorEnableEVMSweepAsset — that helper seeds the checkpoint
// EnableAsset verifies against, and there may be only one per stream.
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
		Deposit: true, Sweep: true,
		Operator: "composition-test-operator", Reason: "operator believed it sweeps",
		VerificationSource: "test",
	}); err != nil {
		t.Fatalf("fiatless enable-asset -sweep failed: %v", err)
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

// TestEVMSweepRefusesASweepEnabledAssetNoPolicyNames pins the CONVERSE of
// TestEVMSweepRefusesAPolicyAssetThatIsNotAdmitted, and the two together are
// what makes the published capability true (R0).
//
// That test proves policy ⊆ admitted. Nothing proved admitted ⊆ policy, and the
// missing half is the one an operator reaches by hand: `enable-asset -sweep` on
// an ERC-20 that EVM_SWEEP_POLICIES_JSON does not name. The write succeeds, the
// lane composes because the policy's own assets are all admitted, and
// PublicAssetCapabilities reports sweeping for the ERC-20 standard on that
// network. The merchant API then intersects a true persisted flag with a true
// runtime capability and publishes `sweep: true` for a token whose selectors —
// keyed on the policy set — can never match it.
//
// evmsweep/policy.go names this exact outcome as the thing to avoid: "the
// database would advertise a capability the lane does not have".
// Both modes are exercised because they are separate call sites. Removing the
// check from either one leaves the other's test green, which is exactly how a
// guard ends up half-installed.
func TestEVMSweepRefusesASweepEnabledAssetNoPolicyNames(t *testing.T) {
	const unpolicedContract = "0x00000000000000000000000000000000000000BE"

	for _, mode := range []config.Mode{config.ModeMainnet, config.ModeTestnet} {
		t.Run(string(mode), func(t *testing.T) {
			chain, db, blockchainID := evmSweepCompositionFixture(t, mode)
			chain.cfg.Sweep = validEVMSweepConfig("[" + validEVMSweepPolicyJSON(
				evmSweepCompositionChainID, "native") + "]")

			// The policy's own asset, admitted through the audited path. Without it
			// the composition refuses for the OTHER reason and proves nothing. On
			// testnet the composition would write this admission itself; doing it
			// here keeps both subtests in the same starting state and seeds the
			// checkpoint EnableAsset verifies against.
			operatorEnableEVMSweepAsset(t, db, blockchainID)
			assetKey := operatorEnableUnpolicedEVMToken(
				t, db, blockchainID, unpolicedContract)

			if admitted := evmSweepAdmittedAssets(t, db, blockchainID); admitted != 2 {
				t.Fatalf("sweep-enabled assets = %d, want 2 (the policy's native plus "+
					"the unpoliced token); the fixture no longer reproduces the case",
					admitted)
			}

			worker, _, err := chain.buildSweepWorker(
				context.Background(), evmSweepCompositionFeePolicies())
			if err == nil {
				t.Fatal("a sweep-enabled asset that no policy names composed a lane, " +
					"so the API would advertise consolidation the planner cannot perform")
			}
			if worker != nil {
				t.Fatal("a refused composition returned a worker")
			}
			if !strings.Contains(err.Error(), assetKey) {
				t.Fatalf("refusal %q does not name the asset an operator has to act on",
					err)
			}
			if !strings.Contains(err.Error(), "EVM_SWEEP_POLICIES_JSON") {
				t.Fatalf("refusal %q does not name the setting that decides this", err)
			}
			// The awaiting-operator sentinel downgrades to "no lane, loud log". This
			// state is the opposite — a gate opened wider than the policy — and must
			// stop the composition rather than quietly disable sweeping.
			if errors.Is(err, errEVMSweepAwaitingOperator) {
				t.Fatal("an over-wide sweep gate was reported as an unopened one, so " +
					"Provision would continue with the lane silently dropped")
			}
		})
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
