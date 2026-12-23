package chains

import (
	"context"
	"math/big"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/evmoutbound"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	sweep_routes "github.com/devforth/fiatless/application/backend/internal/routes/sweeps"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/sethvargo/go-envconfig"
)

// Real addDynamic, not a hand-built resolver map: the mnemonic is dropped before buildSweepLane runs.
func TestADynamicEVMNetworkSweepsWithWhatRealCompositionLeftBehind(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	nodeURL := evmCompositionNodeFor(t, dynamicProvisionChainID)
	blockchainID := seedDynamicMetaNetwork(t, db, dynamicProvisionChainID)
	// Sweeping prices with the network's fee policy; unpriced, the network is skipped for an unrelated reason.
	stageEVMFeePolicy(t, db, blockchainID)

	t.Setenv("DYNAMIC_PROVISION_MNEMONIC", dynamicTestMnemonic)
	t.Setenv("DYNAMIC_PROVISION_RPC_URL", nodeURL)

	chain := &evmChain{}
	if err := envconfig.ProcessWith(context.Background(), &envconfig.Config{
		Target: chain.Config(),
		Lookuper: envconfig.MapLookuper(map[string]string{
			// No built-in mnemonic, so the sweepKeyMaterial fallback cannot stand in for a lost resolver.
			"EVM_OUTBOUND_ENABLED": "true",
		}),
	}); err != nil {
		t.Fatalf("process EVM configuration: %v", err)
	}

	enabled, err := chain.Init(Deps{
		Context: context.Background(), Mode: config.ModeTestnet,
		DB: db, Repos: repositories.NewRepositories(db),
		DynamicEVMProfiles:         dynamicProvisionCatalog(t),
		DynamicEVMAdmissionTimeout: 10 * time.Second,
		DynamicEVMMaxNetworks:      8,
	})
	if err != nil || !enabled {
		t.Fatalf("initialize a sweep-enabled dynamic-only EVM chain: enabled=%v err=%v",
			enabled, err)
	}
	if err := chain.Provision(context.Background()); err != nil {
		t.Fatalf("provision the dynamic network: %v", err)
	}

	keys, ok := chain.dynamicDepositKeys[dynamicProvisionChainID]
	if !ok || keys == nil {
		t.Fatalf("real composition left no deposit keys for chain %d; "+
			"the publish loop dropped the signer the lane derives from",
			dynamicProvisionChainID)
	}

	// The payout lane checks a gas top-up's destination by the same keys: without them it refuses every top-up.
	payouts := reflect.ValueOf(chain.withdrawalWorker).Elem().FieldByName("networks").MapIndex(reflect.ValueOf(blockchainID))
	if payouts.FieldByName("DepositKeys").Pointer() != reflect.ValueOf(keys).Pointer() {
		t.Fatal("the composed payout lane holds no deposit keys of its network")
	}

	worker, _, composed, err := chain.buildSweepLane(
		context.Background(), realCompositionSweepFeePolicies())
	if err != nil {
		t.Fatalf("compose the sweep lane from real composition: %v", err)
	}
	if worker == nil {
		t.Fatal("sweep lane composed no worker on a sweep-enabled deployment")
	}
	if _, took := composed[blockchainID]; !took {
		t.Fatalf("the sweep lane skipped the only network it had (%s); "+
			"composed = %v", blockchainID, composed)
	}

	// The cutover's composition: the payout lane's sweep instance and the planner, every loop of them running clean on
	// a network with nothing to sweep, and Sweep now a pass of that planner.
	ran := 0
	for _, task := range chain.Tasks() {
		if !strings.Contains(task.Name, "-sweep-") {
			continue
		}
		ran++
		if err := task.Do(context.Background()); err != nil {
			t.Errorf("%s failed on a network with nothing to sweep: %v", task.Name, err)
		}
	}
	if ran != 5 {
		t.Fatalf("the composed sweep lane ran %d loops, want the sweep instance's four and the planner", ran)
	}
	opener, ok := chain.SweepSessionOpeners()[blockchainID].(plannerSweepOpener)
	if !ok || opener.Planner != chain.sweepPlanner {
		t.Fatalf("Sweep now on the network is %T, want a pass of the composed planner", chain.SweepSessionOpeners()[blockchainID])
	}
	// The console's Sweep now answers the queued ids and reasons only through a Runner.
	if _, ok := chain.SweepSessionOpeners()[blockchainID].(sweep_routes.Runner); !ok {
		t.Fatal("the composed opener is no sweep_routes.Runner: Sweep now would answer an empty list")
	}
	if err := opener.QueueSessionsNow(context.Background(), blockchainID); err != nil {
		t.Fatalf("Sweep now: %v", err)
	}

	// Anti-vacuity: without the resolver, the same call must skip the network.
	delete(chain.dynamicDepositKeys, dynamicProvisionChainID)
	chain.sweepAssetKeys = nil
	_, _, withoutResolver, err := chain.buildSweepLane(
		context.Background(), realCompositionSweepFeePolicies())
	if err == nil {
		if _, took := withoutResolver[blockchainID]; took {
			t.Fatal("the lane composed the network with its sweep resolver removed: " +
				"the successful composition above does not depend on the signer " +
				"real composition produced")
		}
	}
}

// A network whose GasPriceOracle predeploy has code composes both lanes holding the L1 data fee; one without does not.
func TestAnOPStackNetworkComposesLanesThatHoldItsL1Fee(t *testing.T) {
	for _, test := range []struct {
		name, oracleCode string
		opStack          bool
	}{
		{name: "an OP-stack network", oracleCode: "0x6080604052", opStack: true},
		{name: "a network without the predeploy", oracleCode: "0x"},
	} {
		t.Run(test.name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			head := &atomic.Int64{}
			head.Store(100)
			nodeURL := evmCompositionNodeWithOracle(t, dynamicProvisionChainID, head, test.oracleCode)
			blockchainID := seedDynamicMetaNetwork(t, db, dynamicProvisionChainID)
			stageEVMFeePolicy(t, db, blockchainID)
			t.Setenv("DYNAMIC_PROVISION_MNEMONIC", dynamicTestMnemonic)
			t.Setenv("DYNAMIC_PROVISION_RPC_URL", nodeURL)

			chain := &evmChain{}
			if err := envconfig.ProcessWith(context.Background(), &envconfig.Config{
				Target: chain.Config(),
				Lookuper: envconfig.MapLookuper(map[string]string{
					"EVM_OUTBOUND_ENABLED": "true",
				}),
			}); err != nil {
				t.Fatalf("process EVM configuration: %v", err)
			}
			if enabled, err := chain.Init(Deps{
				Context: context.Background(), Mode: config.ModeTestnet,
				DB: db, Repos: repositories.NewRepositories(db),
				DynamicEVMProfiles:         dynamicProvisionCatalog(t),
				DynamicEVMAdmissionTimeout: 10 * time.Second,
				DynamicEVMMaxNetworks:      8,
			}); err != nil || !enabled {
				t.Fatalf("initialize the EVM chain: enabled=%v err=%v", enabled, err)
			}
			if err := chain.Provision(context.Background()); err != nil {
				t.Fatalf("provision the dynamic network: %v", err)
			}
			if chain.withdrawalWorker == nil || chain.sweepWorker == nil {
				t.Fatalf("composed payout %v and sweep %v lanes, want both", chain.withdrawalWorker, chain.sweepWorker)
			}
			payouts := chain.withdrawalWorker.OPStackNetworks()[blockchainID]
			sweeps := chain.sweepWorker.OPStackNetworks()[blockchainID]
			if payouts != test.opStack || sweeps != test.opStack {
				t.Fatalf("payouts hold the L1 fee: %v, sweeps: %v; want both %v", payouts, sweeps, test.opStack)
			}
		})
	}
}

func realCompositionSweepFeePolicies() map[int64]evmoutbound.NetworkPolicy {
	return map[int64]evmoutbound.NetworkPolicy{
		dynamicProvisionChainID: {
			GasHeadroomBPS: 10_000, BaseFeeHeadroomBPS: 10_000,
			SlowFeeMultiplierBPS: 10_000, NormalFeeMultiplierBPS: 10_000,
			FastFeeMultiplierBPS: 10_000, MaximumGasLimit: 100_000,
			MaximumFeePerGasAtomic: big.NewInt(1_000),
			MaximumTotalFeeAtomic:  big.NewInt(100_000_000),
		},
	}
}
