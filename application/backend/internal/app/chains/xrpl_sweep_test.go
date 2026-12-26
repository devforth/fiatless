package chains

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainids"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	xrplruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/xrpl/runtime"

	"github.com/google/uuid"
	"github.com/sethvargo/go-envconfig"
)

// One XRPL fee: the sweep lane reads the payout lane's XRPL_OUTBOUND_FEE_DROPS and refuses a zero one by that name, and
// one past the planner's 1 XRP ceiling.
func TestTheXRPLSweepPaysThePayoutFee(t *testing.T) {
	t.Parallel()
	chain := &xrplChain{cfg: xrplConfig{
		Mode: config.ModeTestnet, NodeUrl: "http://127.0.0.1:1",
	}, deps: Deps{DB: testutil.NewPostgresDB(t)}}
	if _, _, err := chain.buildSweepLane(uuid.New(), true); err == nil ||
		!strings.Contains(err.Error(), "XRPL_OUTBOUND_FEE_DROPS must be positive") {
		t.Fatalf("a sweep lane with no payout fee: %v, want the refusal naming XRPL_OUTBOUND_FEE_DROPS", err)
	}
	chain.cfg.Outbound.FeeDrops = 1_000_001
	if _, _, err := chain.buildSweepLane(uuid.New(), true); err == nil || !strings.Contains(err.Error(), "1000001 drops") {
		t.Fatalf("a lane priced past the planner's ceiling: %v, want the ceiling's refusal", err)
	}
}

func xrplSweepTestNode(t *testing.T) string {
	t.Helper()
	// On XRPL the CAIP-2 reference is the network_id itself.
	id, err := strconv.ParseUint(xrplruntime.TestnetReference, 10, 32)
	if err != nil {
		t.Errorf("parse the XRPL testnet reference: %v", err)
	}
	return xrplTestNodeReporting(t, map[string]any{
		"build_version": "2.2.0", "network_id": id,
	})
}

func xrplTestNodeReporting(t *testing.T, info map[string]any) string {
	t.Helper()
	return xrplTestNodeAnswering(t, info, nil)
}

// answer serves a method first; false leaves it to the chain's own fixtures.
func xrplTestNodeAnswering(
	t *testing.T, info map[string]any, answer func(method string) (any, bool),
) string {
	t.Helper()
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Method string           `json:"method"`
			Params []map[string]any `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		w.Header().Set("Content-Type", "application/json")
		if answer != nil {
			if reply, ok := answer(request.Method); ok {
				_ = json.NewEncoder(w).Encode(reply)
				return
			}
		}
		switch request.Method {
		case "account_info":
			// Every address a test asks about is unfunded, as a new one is.
			_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{
				"error": "actNotFound", "status": "error", "validated": true,
			}})
		case "server_info":
			_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{
				"info": info, "status": "success",
			}})
		case "ledger":
			hash := "0x" + strings.Repeat("1a", 32)
			parent := "0x" + strings.Repeat("1b", 32)
			_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{
				"validated": true, "ledger_hash": hash, "ledger_index": xrplSweepTestHead,
				"ledger": map[string]any{
					"ledger_hash": hash,
					// rippled quotes ledger_index inside the ledger object and reports it bare in the result.
					"ledger_index": strconv.Itoa(xrplSweepTestHead),
					"parent_hash":  parent,
					"close_time":   time.Now().Add(-time.Minute).Unix() - xrplRippleEpochOffset,
					"closed":       true, "transactions": []any{},
				},
			}})
		default:
			min, max := float64(1), float64(1000)
			if len(request.Params) == 1 {
				if value, ok := request.Params[0]["ledger_index_min"].(float64); ok {
					min = value
				}
				if value, ok := request.Params[0]["ledger_index_max"].(float64); ok {
					max = value
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{
				"transactions": []any{}, "ledger_index_min": min, "ledger_index_max": max,
			}})
		}
	}))
	t.Cleanup(node.Close)
	return node.URL
}

const (
	xrplSweepTestHead = 100
	// Ripple epoch (2000-01-01 UTC) to Unix seconds; close_time is in Ripple epoch.
	xrplRippleEpochOffset = 946684800
)

var xrplSweepProvisionMnemonic = testutil.PrivateMnemonic

func TestXRPLProvisionComposesTheConsolidationLane(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	networkID := chainids.GetXRPLBlockchainID(models.XRPLTestnet)

	chain := &xrplChain{}
	if err := envconfig.ProcessWith(context.Background(), &envconfig.Config{
		Target: chain.Config(), Lookuper: envconfig.MapLookuper(map[string]string{
			"XRPL_WALLET_MNEMONIC": xrplSweepProvisionMnemonic,
			"XRPL_NODE_URL":        xrplSweepTestNode(t),
		}),
	}); err != nil {
		t.Fatalf("process XRPL configuration: %v", err)
	}
	enabled, err := chain.Init(Deps{
		Context: context.Background(), Mode: config.ModeTestnet,
		DB: db, Repos: repositories.NewRepositories(db),
	})
	if err != nil || !enabled {
		t.Fatalf("initialize the XRPL chain: enabled=%v err=%v", enabled, err)
	}

	if err := chain.Provision(context.Background()); err != nil {
		t.Fatalf("provision testnet XRPL: %v", err)
	}
	if chain.sweepWorker == nil {
		t.Fatal("XRPL provisioned no consolidation worker")
	}
	if chain.bundle.HistoryTask() == nil || !chain.bundle.HasHistory() {
		t.Fatal("Provision composed a consolidation lane with no wallet-history lane")
	}
	// The switch alone opens nothing: a policy row does, here the network's default for XRP, written as the system.
	var sweepable, defaults int64
	if err := db.Raw(`
		SELECT (SELECT count(*) FROM chain_sweep_policies WHERE blockchain_id = ? AND enabled),
		       (SELECT count(*) FROM chain_sweep_policies AS policy
		          JOIN chain_assets AS asset ON asset.id = policy.chain_asset_id
		         WHERE policy.blockchain_id = ? AND asset.standard = 'native'
		           AND policy.changed_by = 'system:auto-sweep' AND policy.minimum_sweep_amount = 20)
	`, networkID, networkID).Row().Scan(&sweepable, &defaults); err != nil {
		t.Fatalf("read the provisioned asset state: %v", err)
	}
	if sweepable != 1 || defaults != 1 {
		t.Fatalf("%d XRPL assets sweepable, %d by XRP's default; want XRP alone, by its default", sweepable, defaults)
	}

	scheduled := map[string]bool{}
	for _, task := range chain.Tasks() {
		scheduled[task.Name] = true
	}
	for _, task := range chain.sweepTasks() {
		if !scheduled[task.Name] {
			t.Fatalf("the composed lane's loop %q is not scheduled", task.Name)
		}
	}
	var advertised bool
	for _, capability := range chain.PublicAssetCapabilities() {
		if capability.Standard == models.AssetStandardNative {
			advertised = capability.SweepEnabled
		}
	}
	if !advertised {
		t.Fatal("a provisioned consolidation lane advertises no sweep capability")
	}
}

func TestXRPLAdvertisesExactlyTheComposedLanes(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	nodeURL := xrplSweepTestNode(t)

	composed := provisionedXRPLChain(t, db, nodeURL, nil)
	if composed.withdrawalWorker == nil || composed.sweepWorker == nil {
		t.Fatal("XRPL_OUTBOUND_ENABLED=true composed no withdrawal or no sweep worker")
	}
	native := capabilityFor(t, composed, models.AssetStandardNative)
	if !native.DepositEnabled || !native.WithdrawalEnabled || !native.SweepEnabled {
		t.Fatalf("native capability = %#v, want deposit, withdrawal and sweep", native)
	}
	if keys := native.SweepAssetKeys(); !slices.Equal(keys, []string{"native"}) {
		t.Fatalf("the sweep capability names %v, want XRP alone", keys)
	}

	depositOnly := provisionedXRPLChain(t, db, nodeURL, map[string]string{"XRPL_OUTBOUND_ENABLED": "false"})
	if depositOnly.withdrawalWorker != nil {
		t.Fatal("a deposit-only deployment composed a withdrawal worker")
	}
	if native := capabilityFor(t, depositOnly, models.AssetStandardNative); !native.DepositEnabled ||
		native.WithdrawalEnabled {
		t.Fatalf("deposit-only native capability = %#v, want deposit and no withdrawal", native)
	}

	bare := &xrplChain{cfg: xrplConfig{Mode: config.ModeTestnet}}
	if capabilities := bare.PublicAssetCapabilities(); len(capabilities) != 0 {
		t.Fatalf("an unprovisioned XRPL chain advertised %#v", capabilities)
	}
}

// A person switched the native's default off on an earlier run: no restart turns it back on and nothing sweeps.
func TestAComposedLaneWithNoPolicyYetStillStarts(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	networkID := chainids.GetXRPLBlockchainID(models.XRPLTestnet)
	provisionedXRPLChain(t, db, xrplSweepTestNode(t), nil)
	var native uuid.UUID
	if err := db.Raw(`SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'`, networkID).
		Row().Scan(&native); err != nil {
		t.Fatal(err)
	}
	if _, err := ops.RemoveSweepPolicy(context.Background(), db, ops.RemoveSweepPolicyRequest{
		ChainAssetID: native, Operator: "operator:test", Reason: "stop sweeping XRP",
	}); err != nil {
		t.Fatalf("switch the native's default off: %v", err)
	}
	chain := provisionedXRPLChain(t, db, xrplSweepTestNode(t), nil)
	if chain.sweepWorker == nil {
		t.Fatal("XRPL composed no lane, so this proves nothing")
	}
	var policies int64
	if err := db.Raw(`SELECT count(*) FROM chain_sweep_policies WHERE blockchain_id = ? AND enabled`, networkID).
		Scan(&policies).Error; err != nil || policies != 0 {
		t.Fatalf("the lane turned on %d policies over a person's off (%v)", policies, err)
	}

	store, err := repositories.NewSQLExternalAPIStore(
		db, []uuid.UUID{networkID}, nil, chain.PublicAssetCapabilities())
	if err != nil {
		t.Fatalf("the API store refused a lane with no sweep policy: %v", err)
	}
	listed, err := store.ListAssets(context.Background(), repositories.AssetListQuery{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	deposits := 0
	for _, asset := range listed {
		if asset.NetworkID != networkID {
			continue
		}
		if asset.DepositEnabled {
			deposits++
		}
		if asset.SweepEnabled {
			t.Errorf("%s advertises a sweep no policy allows", asset.AssetKey)
		}
	}
	if deposits == 0 {
		t.Fatal("no XRPL asset takes deposits, so the store never applied the capability")
	}

	ran := 0
	for _, task := range chain.Tasks() {
		if !strings.Contains(task.Name, "-sweep-") {
			continue
		}
		ran++
		if err := task.Do(context.Background()); err != nil {
			t.Errorf("%s failed with no policy: %v", task.Name, err)
		}
	}
	if ran == 0 {
		t.Fatal("the composed lane scheduled no sweep task")
	}
}
