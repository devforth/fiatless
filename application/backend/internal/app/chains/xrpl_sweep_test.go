package chains

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/evmsweep"
	"fiatless/internal/historybackfill"
	"fiatless/internal/models"
	"fiatless/internal/ops"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
	"fiatless/internal/xrploutbound"

	chainxrpl "fiatless/internal/chainsync/xrpl"
	xrplruntime "fiatless/internal/chainsync/xrpl/runtime"

	"github.com/google/uuid"
	"github.com/sethvargo/go-envconfig"
	"gorm.io/gorm"
)

// Every field explicit: env defaults come from the loader, not the zero value.
func xrplSweepTestConfig() evmsweep.XRPLSweepTaskConfig {
	return evmsweep.XRPLSweepTaskConfig{Enabled: true}
}

// One XRPL fee: the sweep lane reads the payout lane's XRPL_OUTBOUND_FEE_DROPS and refuses a zero one by that name.
func TestTheXRPLSweepPaysThePayoutFee(t *testing.T) {
	t.Parallel()
	chain := &xrplChain{cfg: xrplConfig{
		Mode: config.ModeTestnet, NodeUrl: "http://127.0.0.1:1", Sweep: xrplSweepTestConfig(),
	}, deps: Deps{DB: testutil.NewPostgresDB(t)}}
	if _, err := chain.buildSweepWorker(uuid.New(), false); err == nil ||
		!strings.Contains(err.Error(), "XRPL_OUTBOUND_FEE_DROPS must be positive") {
		t.Fatalf("a sweep lane with no payout fee: %v, want the refusal naming XRPL_OUTBOUND_FEE_DROPS", err)
	}
}

// Switched off (on when unset, config.ReadSettings), the lane composes nothing.
func TestXRPLConsolidationSwitchedOffComposesNothing(t *testing.T) {
	t.Parallel()
	bare := &xrplChain{cfg: xrplConfig{Mode: config.ModeTestnet}}
	worker, err := bare.buildSweepWorker(uuid.New(), false)
	if err != nil {
		t.Fatalf("an unconfigured XRPL chain refused to compose: %v", err)
	}
	if worker != nil {
		t.Fatal("XRPL composed a consolidation worker with XRPL_SWEEP_ENABLED=false")
	}
}

func TestXRPLConsolidationIsRefusedOnMainnet(t *testing.T) {
	t.Parallel()
	mainnet := &xrplChain{cfg: xrplConfig{
		Mode: config.ModeMainnet, NodeUrl: "http://127.0.0.1:1",
		Sweep:    xrplSweepTestConfig(),
		Outbound: xrploutbound.TaskConfig{FeeDrops: 20},
	}}
	worker, err := mainnet.buildSweepWorker(uuid.New(), false)
	if worker != nil {
		t.Fatal("XRPL composed a consolidation worker on mainnet")
	}
	if err == nil {
		t.Fatal("mainnet XRPL consolidation was admitted")
	}
	for _, required := range []string{
		"XRPL_SWEEP_ENABLED=true is refused on mainnet",
		"have not been accepted on testnet since September 2026.",
		"XRPL_OUTBOUND_ENABLED and XRPL_SWEEP_ENABLED",
	} {
		if !strings.Contains(err.Error(), required) {
			t.Fatalf("the mainnet refusal does not mention %q: %v", required, err)
		}
	}

	testnet := &xrplChain{cfg: xrplConfig{
		Mode: config.ModeTestnet, NodeUrl: "http://127.0.0.1:1",
		Sweep:    xrplSweepTestConfig(),
		Outbound: xrploutbound.TaskConfig{FeeDrops: 20},
	}}
	_, err = testnet.buildSweepWorker(uuid.New(), false)
	if err == nil {
		t.Fatal("the testnet path composed a worker with no database at all")
	}
	if strings.Contains(err.Error(), "refused on mainnet") {
		t.Fatalf("the testnet path hit the MAINNET refusal: %v", err)
	}
}

func TestXRPLComposesTheConsolidationLaneAndItsSchedule(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	networkID := constants.GetXRPLBlockchainID(models.XRPLTestnet)
	seedHistoryNetwork(t, db, networkID, "xrpl-sweep", "XRPL Testnet",
		models.BlockchainNetwork(models.XRPLTestnet), 6)
	seedActiveDepositWallet(t, db, networkID, "xrpl_classic", xrplTestAddress)
	seedHistoryCheckpoint(t, db, networkID, chainxrpl.Stream, xrplTestLedgerHash)
	enterXRPLNativeSweepPolicy(t, db, networkID)

	chain := &xrplChain{
		cfg: xrplConfig{
			Mode: config.ModeTestnet, NodeUrl: xrplSweepTestNode(t), RPS: 50,
			Canonical: xrplruntime.Config{
				History: historybackfill.DefaultConfig(),
			},
			Sweep:    xrplSweepTestConfig(),
			Outbound: xrploutbound.TaskConfig{FeeDrops: 20},
		},
		deps: Deps{DB: db},
	}

	if _, err := chain.buildSweepWorker(networkID, false); err == nil ||
		!strings.Contains(err.Error(), "history_sync_status") {
		t.Fatalf("a consolidation lane composed without the history lane: %v", err)
	}

	history := composedXRPLHistoryLane(t, db, chain, networkID)
	worker, err := chain.buildSweepWorker(networkID, history)
	if err != nil {
		t.Fatalf("compose the XRPL consolidation lane: %v", err)
	}
	if worker == nil {
		t.Fatal("XRPL_SWEEP_ENABLED=true composed no consolidation worker")
	}

	want := map[string]bool{
		"canonical-xrpl-sweep-session":        false,
		"canonical-xrpl-sweep-planning":       false,
		"canonical-xrpl-sweep-reserve":        false,
		"canonical-xrpl-sweep-broadcast":      false,
		"canonical-xrpl-sweep-settlement":     false,
		"canonical-xrpl-sweep-recovery":       false,
		"canonical-xrpl-sweep-expiry":         false,
		"canonical-xrpl-sweep-reconciliation": false,
		"canonical-xrpl-sweep-unpreparable":   false,
	}
	scheduled := worker.Tasks(chain.cfg.Sweep)
	if len(scheduled) != len(want) {
		t.Fatalf("the lane schedules %d loops, want %d", len(scheduled), len(want))
	}
	for _, task := range scheduled {
		seen, expected := want[task.Name]
		if !expected {
			t.Fatalf("the lane schedules an unexpected loop %q", task.Name)
		}
		if seen {
			t.Fatalf("the lane schedules %q twice", task.Name)
		}
		if task.Do == nil {
			t.Fatalf("the loop %q has nothing to run", task.Name)
		}
		if task.CycleDelay == nil || *task.CycleDelay <= 0 {
			t.Fatalf("the loop %q has no positive cycle delay", task.Name)
		}
		want[task.Name] = true
	}
	names := worker.TaskNames(chain.cfg.Sweep)
	if len(names) != len(scheduled) {
		t.Fatalf("TaskNames reports %d loops, Tasks schedules %d",
			len(names), len(scheduled))
	}
	for index, name := range names {
		if name != scheduled[index].Name {
			t.Fatalf("TaskNames[%d] is %q, Tasks[%d] is %q",
				index, name, index, scheduled[index].Name)
		}
	}

	// The planner prices with the payout lane's fee: past the planner's 1 XRP ceiling, the lane is refused.
	chain.cfg.Outbound.FeeDrops = 1_000_001
	if _, err := chain.buildSweepWorker(networkID, history); err == nil || !strings.Contains(err.Error(), "1000001 drops") {
		t.Fatalf("a lane priced past the planner's ceiling: %v, want the ceiling's refusal", err)
	}
	chain.cfg.Outbound.FeeDrops = 20

	// Quarantine removes the policy, so the lane composes with nothing to plan.
	if err := db.Exec(`
		UPDATE chain_asset_states
		   SET state = 'quarantined', reason_code = 'test_quarantine',
		       deposit_enabled = false, withdraw_enabled = false, sweep_enabled = false,
		       updated_at = clock_timestamp()
		 WHERE blockchain_id = ?
	`, networkID).Error; err != nil {
		t.Fatalf("quarantine the asset: %v", err)
	}
	if _, err := chain.buildSweepWorker(networkID, history); err != nil {
		t.Fatalf("a lane with no policy left must still compose: %v", err)
	}
	if keys := chain.sweepAssetKeys(); len(keys) != 0 {
		t.Fatalf("a quarantined asset is still advertised for sweeping: %v", keys)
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

	xrplSweepProvisionMnemonic = "abandon abandon abandon abandon abandon abandon " +
		"abandon abandon abandon abandon abandon about"
)

func TestXRPLProvisionComposesTheConsolidationLane(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	networkID := constants.GetXRPLBlockchainID(models.XRPLTestnet)

	chain := &xrplChain{}
	if err := envconfig.ProcessWith(context.Background(), &envconfig.Config{
		Target: chain.Config(), Lookuper: envconfig.MapLookuper(map[string]string{
			"XRPL_WALLET_MNEMONIC": xrplSweepProvisionMnemonic,
			"XRPL_NODE_URL":        xrplSweepTestNode(t),
			"XRPL_SWEEP_ENABLED":   "true",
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
		t.Fatal("XRPL_SWEEP_ENABLED=true provisioned no consolidation worker")
	}
	if chain.bundle.HistoryTask() == nil || !chain.bundle.HasHistory() {
		t.Fatal("Provision composed a consolidation lane with no wallet-history lane")
	}
	// The switch alone opens nothing: a policy does, here the network's default for XRP, written as the system.
	var sweepable, defaults int64
	if err := db.Raw(`
		SELECT (SELECT count(*) FROM chain_asset_states WHERE blockchain_id = ? AND sweep_enabled),
		       (SELECT count(*) FROM chain_sweep_policies AS policy
		          JOIN chain_assets AS asset ON asset.id = policy.chain_asset_id
		         WHERE policy.blockchain_id = ? AND asset.standard = 'native'
		           AND policy.created_by = 'system:auto-sweep' AND policy.minimum_sweep_amount = 20)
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
	for _, name := range chain.sweepWorker.TaskNames(chain.cfg.Sweep) {
		if !scheduled[name] {
			t.Fatalf("the composed lane's loop %q is not scheduled", name)
		}
	}
	if err := chain.ValidateTasks(chain.Tasks()); err != nil {
		t.Fatalf("the provisioned schedule failed its own coverage check: %v", err)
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

func TestXRPLRefusesASweepEnabledIOUNoPolicyNames(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	networkID := constants.GetXRPLBlockchainID(models.XRPLTestnet)
	seedHistoryNetwork(t, db, networkID, "xrpl-unpoliced", "XRPL Testnet",
		models.BlockchainNetwork(models.XRPLTestnet), 6)
	seedActiveDepositWallet(t, db, networkID, "xrpl_classic", xrplTestAddress)
	seedHistoryCheckpoint(t, db, networkID, chainxrpl.Stream, xrplTestLedgerHash)
	enterXRPLNativeSweepPolicy(t, db, networkID)

	chain := &xrplChain{
		cfg: xrplConfig{
			Mode: config.ModeTestnet, NodeUrl: xrplSweepTestNode(t), RPS: 50,
			Canonical: xrplruntime.Config{
				History: historybackfill.DefaultConfig(),
			},
			Sweep:    xrplSweepTestConfig(),
			Outbound: xrploutbound.TaskConfig{FeeDrops: 20},
		},
		deps: Deps{DB: db},
	}
	history := composedXRPLHistoryLane(t, db, chain, networkID)

	// Anti-vacuity: a guard that always refused would pass the assertion below.
	worker, err := chain.buildSweepWorker(networkID, history)
	if err != nil || worker == nil {
		t.Fatalf("the policed native asset did not compose a lane: worker=%v err=%v",
			worker, err)
	}

	// An issuer distinct from the deposit wallet, so the asset key provably comes from the issuer.
	assetKey := operatorEnableUnpolicedXRPLIOU(
		t, db, networkID, "USD", "rPT1Sjq2YGrBMTttX4GZHjKu9dyfzbpAYe")

	_, err = chain.buildSweepWorker(networkID, history)
	if err == nil {
		t.Fatal("an IOU with the sweep capability and no policy composed a lane")
	}
	if !strings.Contains(err.Error(), assetKey) {
		t.Fatalf("the refusal does not name the offending asset %q: %v", assetKey, err)
	}
	if !strings.Contains(err.Error(), "no sweep policy") {
		t.Fatalf("the refusal does not say what is missing: %v", err)
	}

	// Anti-vacuity: the remedy must restore the lane, or a guard that refuses forever would pass.
	if err := db.Exec(`
		UPDATE chain_asset_states SET sweep_enabled = false
		 WHERE chain_asset_id = (SELECT id FROM chain_assets WHERE asset_key = ?)
	`, assetKey).Error; err != nil {
		t.Fatalf("withdraw the sweep gate: %v", err)
	}
	if worker, err := chain.buildSweepWorker(networkID, history); err != nil || worker == nil {
		t.Fatalf("withdrawing the gate did not restore the lane: worker=%v err=%v",
			worker, err)
	}
}

func operatorEnableUnpolicedXRPLIOU(
	t *testing.T, db *gorm.DB, blockchainID uuid.UUID, currency, issuer string,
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
	// Issuers need approval first: two issuers' "USD" are different money.
	if err := ops.ApproveXRPLIssuer(context.Background(), db, ops.ApproveXRPLIssuerRequest{
		BlockchainID: blockchainID, Issuer: issuer,
		Operator: "listing@example.com", Reason: "merchant requested this issuer",
	}); err != nil {
		t.Fatalf("fiatless approve-xrpl-issuer failed: %v", err)
	}
	admitted, err := ops.AdmitAsset(context.Background(), db, ops.AdmitAssetRequest{
		BlockchainID: blockchainID, Standard: models.AssetStandardXRPLIssued,
		Contract: currency, Issuer: issuer, Coin: native.CoinID.String(),
		Operator: "listing@example.com", Reason: "merchant requested this IOU",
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
		UPDATE chain_asset_states SET sweep_enabled = true, updated_at = clock_timestamp()
		 WHERE chain_asset_id = ?`, admitted.ChainAssetID).Error; err != nil {
		t.Fatalf("grant the capability by hand: %v", err)
	}
	var key struct {
		AssetKey string `gorm:"column:asset_key"`
	}
	if err := db.Raw(`SELECT asset_key FROM chain_assets WHERE id = ?`,
		admitted.ChainAssetID).Scan(&key).Error; err != nil {
		t.Fatalf("read the admitted asset key: %v", err)
	}
	if key.AssetKey == "" {
		t.Fatal("the admission derived no asset key")
	}
	return key.AssetKey
}

func composedXRPLHistoryLane(
	t *testing.T, db *gorm.DB, chain *xrplChain, networkID uuid.UUID,
) bool {
	t.Helper()
	discovery, ledgers, err := chain.historySources()
	if err != nil {
		t.Fatalf("compose the XRPL history sources: %v", err)
	}
	assets, err := xrplruntime.LoadAssets(context.Background(), db, xrplruntime.Network{
		BlockchainID: networkID, Reference: xrplruntime.TestnetReference,
		HistoryDiscovery: discovery, HistoryLedgers: ledgers,
	}, chain.cfg.Canonical)
	if err != nil {
		t.Fatalf("compose the XRPL history lane: %v", err)
	}
	if assets.History == nil || assets.History.Activation == nil {
		t.Fatal("the XRPL runtime composed no history lane")
	}
	return true
}

// By SQL: the history fixture has no chain_runtime_identities row for the policy door to join.
func enterXRPLNativeSweepPolicy(t *testing.T, db *gorm.DB, networkID uuid.UUID) {
	t.Helper()
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`
			UPDATE chain_asset_states AS state
			   SET sweep_enabled = true, updated_at = clock_timestamp()
			  FROM chain_assets AS asset
			 WHERE asset.id = state.chain_asset_id AND state.blockchain_id = ?
			   AND asset.standard = 'native'`, networkID).Error; err != nil {
			return err
		}
		return tx.Exec(`
			INSERT INTO chain_sweep_policies (
				chain_asset_id, blockchain_id, minimum_sweep_amount, retain_amount,
				created_by, change_reason)
			SELECT state.chain_asset_id, state.blockchain_id, 0.000001, 0.5,
			       'xrpl-sweep-test', 'fixture'
			  FROM chain_asset_states AS state
			  JOIN chain_assets AS asset ON asset.id = state.chain_asset_id
			 WHERE state.blockchain_id = ? AND asset.standard = 'native'`,
			networkID).Error
	}); err != nil {
		t.Fatalf("enter the XRPL native sweep policy: %v", err)
	}
}
