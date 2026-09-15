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
	"fiatless/internal/walletallocation"

	chainxrpl "fiatless/internal/chainsync/xrpl"
	xrplruntime "fiatless/internal/chainsync/xrpl/runtime"

	"github.com/google/uuid"
	"github.com/sethvargo/go-envconfig"
	"gorm.io/gorm"
)

// xrplSweepTestConfig is a fully populated consolidation configuration.
//
// Every field is set explicitly because env defaults are applied by the config
// loader, not by the zero value — a test that relied on them would be testing a
// struct nobody constructs, and would pass on a config the process refuses.
func xrplSweepTestConfig() evmsweep.XRPLSweepTaskConfig {
	return evmsweep.XRPLSweepTaskConfig{Enabled: true, FeeDrops: 20, PollInterval: 30 * time.Second}
}

const xrplSweepTestPolicies = `[{"asset_key":"native",` +
	`"minimum_sweep_amount":"0.000001","retain_amount":"0.5"}]`

// TestXRPLConsolidationIsOffByDefault proves the lane composes nothing until an
// operator asks for it.
//
// It calls the real composition function rather than reading a flag, because
// "default off" is a property of what gets BUILT: a worker that existed with the
// switch unset would be scheduled by Tasks and would start consolidating.
func TestXRPLConsolidationIsOffByDefault(t *testing.T) {
	bare := &xrplChain{cfg: xrplConfig{Mode: config.ModeTestnet}}
	worker, err := bare.buildSweepWorker(uuid.New(), nil)
	if err != nil {
		t.Fatalf("an unconfigured XRPL chain refused to compose: %v", err)
	}
	if worker != nil {
		t.Fatal("XRPL composed a consolidation worker with XRPL_SWEEP_ENABLED unset")
	}

	// And a policy present with the switch off is named rather than ignored. An
	// operator who wrote one believes consolidation is configured; silently
	// dropping it is how a treasury goes unrefilled for a month.
	misconfigured := &xrplChain{cfg: xrplConfig{
		Mode: config.ModeTestnet, SweepPoliciesJSON: xrplSweepTestPolicies,
	}}
	_, err = misconfigured.buildSweepWorker(uuid.New(), nil)
	if err == nil || !strings.Contains(err.Error(), "XRPL_SWEEP_ENABLED=true") {
		t.Fatalf("a policy without the switch produced %v", err)
	}
}

// TestXRPLConsolidationIsRefusedOnMainnet is the containment U10 owns.
//
// The refusal is NOT that the lane could double-pay — an XRPL consolidation
// carries a per-account sequence, so two signings at one sequence are mutually
// exclusive on chain. It is that a consolidation which never lands cannot
// release its fee hold, because protect_evm_sweep_leg_execution's no-send proof
// reads the Tron sidecar by name. The hold then understates the project's
// available balance permanently.
//
// The testnet half is what makes this non-vacuous. With the SAME configuration
// the mainnet arm is not what stops it — a different, later refusal is — so a
// day when the mainnet check silently stopped firing would show up here.
func TestXRPLConsolidationIsRefusedOnMainnet(t *testing.T) {
	mainnet := &xrplChain{cfg: xrplConfig{
		Mode: config.ModeMainnet, NodeUrl: "http://127.0.0.1:1",
		Sweep: xrplSweepTestConfig(), SweepPoliciesJSON: xrplSweepTestPolicies,
	}}
	worker, err := mainnet.buildSweepWorker(uuid.New(), nil)
	if worker != nil {
		t.Fatal("XRPL composed a consolidation worker on mainnet")
	}
	if err == nil {
		t.Fatal("mainnet XRPL consolidation was admitted")
	}
	for _, required := range []string{
		"XRPL_SWEEP_ENABLED=true is refused on mainnet",
		"fee hold",
		"docs/V1-DEFINITION-OF-DONE.md",
	} {
		if !strings.Contains(err.Error(), required) {
			t.Fatalf("the mainnet refusal does not mention %q: %v", required, err)
		}
	}

	testnet := &xrplChain{cfg: xrplConfig{
		Mode: config.ModeTestnet, NodeUrl: "http://127.0.0.1:1",
		Sweep: xrplSweepTestConfig(), SweepPoliciesJSON: xrplSweepTestPolicies,
	}}
	_, err = testnet.buildSweepWorker(uuid.New(), nil)
	if err == nil {
		t.Fatal("the testnet path composed a worker with no database at all")
	}
	if strings.Contains(err.Error(), "refused on mainnet") {
		t.Fatalf("the testnet path hit the MAINNET refusal: %v", err)
	}
}

// TestXRPLComposesTheConsolidationLaneAndItsSchedule is the reachability proof.
//
// Nothing is injected. The history lane is composed by the runtime's own
// LoadAssets, the sweep worker by buildSweepWorker — the same two compositions
// Provision performs, in the same order — against a real database and a real
// HTTP node. A test that assigned c.sweepWorker directly would prove only that
// a pointer can be non-nil.
//
// The ORDER is load bearing and is asserted: buildSweepWorker refuses outright
// until the history lane exists, because nextReservableSweepItem requires
// deposit.history_sync_status = 'completed' and that lane is its only writer. A
// consolidation lane composed without it would claim nothing forever while
// reporting success on every tick.
func TestXRPLComposesTheConsolidationLaneAndItsSchedule(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID := constants.GetXRPLBlockchainID(models.XRPLTestnet)
	seedHistoryNetwork(t, db, networkID, "xrpl-sweep", "XRPL Testnet",
		models.BlockchainNetwork(models.XRPLTestnet), 6)
	seedActiveDepositWallet(t, db, networkID, "xrpl_classic", xrplTestAddress)
	seedHistoryCheckpoint(t, db, networkID, chainxrpl.Stream, xrplTestLedgerHash)
	// Provisioning writes this from XRPL_SWEEP_ENABLED; the history fixture does
	// not, so the flag is set here as provisioning would.
	markXRPLSweepEnabled(t, db, networkID)

	chain := &xrplChain{
		cfg: xrplConfig{
			Mode: config.ModeTestnet, NodeUrl: xrplSweepTestNode(t), RPS: 50,
			Canonical: xrplruntime.Config{
				HistoryMaximumAttempts: 5,
				History:                historybackfill.DefaultConfig(),
			},
			Sweep: xrplSweepTestConfig(), SweepPoliciesJSON: xrplSweepTestPolicies,
		},
		deps: Deps{DB: db},
	}

	// FIRST, without the history lane: the refusal must name it rather than
	// composing a lane that silently claims nothing.
	if _, err := chain.buildSweepWorker(networkID, nil); err == nil ||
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

	// The SCHEDULE, derived from the worker rather than restated. A lane short one
	// loop starts cleanly and then simply does not do that part of its job, which
	// is the failure mode this codebase has hit repeatedly.
	want := map[string]bool{
		"canonical-xrpl-sweep-session":    false,
		"canonical-xrpl-sweep-planning":   false,
		"canonical-xrpl-sweep-reserve":    false,
		"canonical-xrpl-sweep-broadcast":  false,
		"canonical-xrpl-sweep-settlement": false,
		"canonical-xrpl-sweep-recovery":   false,
		// The exit that releases a leg rejected before its send (version 28).
		"canonical-xrpl-sweep-expiry": false,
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
	// TaskNames must agree with Tasks. It is what the coverage check reads, and a
	// hand-maintained list falling behind is how a lane refuses every start with
	// no clue why.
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

	// And the quarantine gate: an asset that stops being sweepable after
	// provisioning must stop the lane rather than make it silent.
	if err := db.Exec(`
		UPDATE chain_asset_states SET sweep_enabled = false WHERE blockchain_id = ?
	`, networkID).Error; err != nil {
		t.Fatalf("quarantine the asset: %v", err)
	}
	if _, err := chain.buildSweepWorker(networkID, history); err == nil ||
		!strings.Contains(err.Error(), "sweep_enabled") {
		t.Fatalf("a quarantined asset composed a lane anyway: %v", err)
	}
}

// TestXRPLSweepPoliciesAreParsedStrictly proves a typo is a startup failure
// rather than a silent default.
//
// A misspelled "retain_amount" that decoded to the zero value would consolidate
// an account down to its bare reserve on every sweep, and nothing about the
// resulting plan would look wrong.
func TestXRPLSweepPoliciesAreParsedStrictly(t *testing.T) {
	for name, raw := range map[string]string{
		"an unknown field": `[{"asset_key":"native","minimum_sweep_amount":"0.000001",` +
			`"retain_amount":"0.5","retian_amount":"0.5"}]`,
		"a duplicate member": `[{"asset_key":"native","asset_key":"native",` +
			`"minimum_sweep_amount":"0.000001","retain_amount":"0.5"}]`,
		"trailing data": `[{"asset_key":"native","minimum_sweep_amount":"0.000001",` +
			`"retain_amount":"0.5"}] {}`,
		"an object rather than an array": `{"asset_key":"native"}`,
		// An issued currency cannot be enrolled as a sweep item at all — it is
		// amount_model 'xrpl_decimal' with NULL decimals — so a policy naming one
		// must fail here rather than start a lane that claims nothing.
		"an issued currency": `[{"asset_key":"xrpl:USD:rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",` +
			`"minimum_sweep_amount":"0.000001","retain_amount":"0.5"}]`,
	} {
		chain := &xrplChain{cfg: xrplConfig{
			Mode: config.ModeTestnet, NodeUrl: "http://127.0.0.1:1",
			Sweep: xrplSweepTestConfig(), SweepPoliciesJSON: raw,
		}}
		if _, err := chain.buildSweepWorker(uuid.New(), nil); err == nil {
			t.Fatalf("%s was accepted", name)
		}
	}

	// And the well-formed one gets PAST parsing, so the refusals above are the
	// parser and not a blanket rejection.
	chain := &xrplChain{cfg: xrplConfig{
		Mode: config.ModeTestnet, NodeUrl: "http://127.0.0.1:1",
		Sweep: xrplSweepTestConfig(), SweepPoliciesJSON: xrplSweepTestPolicies,
	}}
	_, err := chain.buildSweepWorker(uuid.New(), nil)
	if err == nil {
		t.Fatal("a chain with no database composed a worker")
	}
	if strings.Contains(err.Error(), "XRPL_SWEEP_POLICIES_JSON") ||
		strings.Contains(err.Error(), "asset key") {
		t.Fatalf("the valid policy was refused by the parser: %v", err)
	}
}

// markXRPLSweepEnabled sets the flag provisioning writes from
// XRPL_SWEEP_ENABLED, which the history fixture does not.
func markXRPLSweepEnabled(t *testing.T, db *gorm.DB, networkID uuid.UUID) {
	t.Helper()
	if err := db.Exec(`
		UPDATE chain_asset_states SET sweep_enabled = true WHERE blockchain_id = ?
	`, networkID).Error; err != nil {
		t.Fatalf("mark the XRPL native asset sweepable: %v", err)
	}
}

// xrplSweepTestNode answers every read a start-up makes of a rippled: the
// runtime's `server_info` identity probe, the `ledger` call its checkpoint
// anchors on, and the history adapter's `account_tx` range probe.
//
// The sweep lane itself makes no call at construction — its node adapter is
// built, not used — which is deliberate: a deployment must be able to start
// while its node is briefly unreachable.
func xrplSweepTestNode(t *testing.T) string {
	t.Helper()
	// network_id is the ONLY signal that names the network on XRPL, and it is
	// reported from rippled 1.11. The value is derived from the CAIP-2 reference
	// the runtime serves, because on this chain they are the same number — a
	// fixture holding two copies could drift, and a node on another network is
	// one Provision is right to refuse.
	id, err := strconv.ParseUint(xrplruntime.TestnetReference, 10, 32)
	if err != nil {
		t.Errorf("parse the XRPL testnet reference: %v", err)
	}
	return xrplTestNodeReporting(t, map[string]any{
		"build_version": "2.2.0", "network_id": id,
	})
}

// xrplTestNodeReporting is the same node with its server_info `info` block under
// the caller's control, so a test can serve the two answers a real deployment
// can actually receive from the wrong node: another network's id, and — from a
// rippled older than 1.11 — no network_id at all.
func xrplTestNodeReporting(t *testing.T, info map[string]any) string {
	t.Helper()
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Method string           `json:"method"`
			Params []map[string]any `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		w.Header().Set("Content-Type", "application/json")
		switch request.Method {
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
					// rippled quotes the sequence inside the ledger object and reports
					// it bare in the enclosing result. Spell both, as a real node does.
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
	// xrplSweepTestHead is the validated ledger the fake node serves, which is
	// where the canonical checkpoint anchors.
	xrplSweepTestHead = 100
	// xrplRippleEpochOffset converts the Ripple epoch (2000-01-01T00:00:00Z) to
	// Unix seconds, which is the form a ledger's close_time is reported in.
	xrplRippleEpochOffset = 946684800

	xrplSweepProvisionMnemonic = "abandon abandon abandon abandon abandon abandon " +
		"abandon abandon abandon abandon abandon about"
)

// TestXRPLProvisionComposesTheConsolidationLane is the reachability proof, and
// it goes through the real Provision.
//
// Nothing is injected and nothing is pre-set. The chain is configured from its
// own env tags, initialised with a real wallet manager, and provisioned against
// a real database and a real HTTP node — which is the ONLY way to show that
// XRPL_SWEEP_ENABLED=true actually produces a running lane. Every other test in
// this file calls buildSweepWorker directly, and buildSweepWorker cannot see the
// two things Provision alone does: it writes chain_asset_states.sweep_enabled
// from the same flag, and it composes the history lane the sweep gate demands
// FIRST. A Provision that did either in the wrong order would refuse startup, or
// worse, compose a lane whose claim query matches nothing forever.
func TestXRPLProvisionComposesTheConsolidationLane(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	networkID := constants.GetXRPLBlockchainID(models.XRPLTestnet)

	chain := &xrplChain{}
	if err := envconfig.ProcessWith(context.Background(), &envconfig.Config{
		Target: chain.Config(), Lookuper: envconfig.MapLookuper(map[string]string{
			"XRPL_WALLET_MNEMONIC":     xrplSweepProvisionMnemonic,
			"XRPL_NODE_URL":            xrplSweepTestNode(t),
			"XRPL_CANONICAL_ENABLED":   "true",
			"XRPL_SWEEP_ENABLED":       "true",
			"XRPL_SWEEP_POLICIES_JSON": xrplSweepTestPolicies,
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
	// The history lane came with it. Without one every deposit account stays at
	// history_sync_status='pending', which the sweep claim query excludes — so a
	// lane composed without it consolidates nothing and reports success forever.
	if chain.bundle.HistoryTask() == nil || chain.ActivationHook() == nil {
		t.Fatal("Provision composed a consolidation lane with no wallet-history lane")
	}
	// The flag the claim query reads, written by provisioning from the same
	// setting. It defaults to false and has no other writer: a Provision that
	// passed SweepEnabled through wrongly would compose a perfectly healthy lane
	// that claims nothing.
	var sweepable int64
	if err := db.Raw(`
		SELECT count(*) FROM chain_asset_states
		 WHERE blockchain_id = ? AND sweep_enabled AND state = 'active'
	`, networkID).Scan(&sweepable).Error; err != nil {
		t.Fatalf("read the provisioned asset state: %v", err)
	}
	if sweepable != 1 {
		t.Fatalf("%d provisioned XRPL assets are sweepable, want 1", sweepable)
	}

	// The SCHEDULE this process will actually run, taken off the chain rather
	// than off the worker: Tasks is what the runner reads, and a lane that
	// composed but was never scheduled is invisible.
	scheduled := map[string]bool{}
	for _, task := range chain.Tasks() {
		scheduled[task.Name] = true
	}
	for _, name := range chain.sweepWorker.TaskNames(chain.cfg.Sweep) {
		if !scheduled[name] {
			t.Fatalf("the composed lane's loop %q is not scheduled", name)
		}
	}
	// And the schedule accounts for itself, which is what stops a loop from
	// existing with nothing watching it.
	if err := chain.ValidateTasks(chain.Tasks()); err != nil {
		t.Fatalf("the provisioned schedule failed its own coverage check: %v", err)
	}
	// The lane advertises itself only because a worker was COMPOSED. Public
	// admission ANDs this with the database flag, so a capability reported off
	// configuration would admit money for a lane this process does not run.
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

// TestXRPLRefusesASweepEnabledIOUNoPolicyNames is the CONVERSE of the quarantine
// gate above, and until this landed no non-EVM chain had it.
//
// The quarantine gate asks "is there at least one asset to sweep" and catches a
// lane composed over nothing. This asks "is every sweepable asset one this
// process can plan" and catches the opposite: a capability the lane does not
// have.
//
// # Why this is a money defect rather than a tidiness one
//
// A sweep claim resolves its policy by {namespace, reference, asset_key}. An
// asset with no entry returns ErrPolicyUnavailable and is skipped — silently, on
// every tick, forever. Meanwhile chain_asset_states.sweep_enabled is true, so the
// merchant API advertises consolidation for it, and the forward guard stays
// satisfied by the native asset that DOES have a policy. Nothing fails and
// nothing logs.
//
// EVM has refused this since R0. Tron, Solana and XRPL parse per-asset policies
// with the same strict parser into the same map and had no equivalent check, so
// on those chains the disagreement was permanent rather than lasting until the
// next restart.
//
// The state is reached the way an operator reaches it — `fiatless admit-asset`
// then `fiatless enable-asset -sweep`, both the real ops commands — not by
// writing sweep_enabled with an UPDATE. An IOU is admitted inert with
// sweep_enabled = false; only the enable command turns it on, and it consults no
// policy.
func TestXRPLRefusesASweepEnabledIOUNoPolicyNames(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID := constants.GetXRPLBlockchainID(models.XRPLTestnet)
	seedHistoryNetwork(t, db, networkID, "xrpl-unpoliced", "XRPL Testnet",
		models.BlockchainNetwork(models.XRPLTestnet), 6)
	seedActiveDepositWallet(t, db, networkID, "xrpl_classic", xrplTestAddress)
	seedHistoryCheckpoint(t, db, networkID, chainxrpl.Stream, xrplTestLedgerHash)
	markXRPLSweepEnabled(t, db, networkID)

	chain := &xrplChain{
		cfg: xrplConfig{
			Mode: config.ModeTestnet, NodeUrl: xrplSweepTestNode(t), RPS: 50,
			Canonical: xrplruntime.Config{
				HistoryMaximumAttempts: 5,
				History:                historybackfill.DefaultConfig(),
			},
			Sweep: xrplSweepTestConfig(), SweepPoliciesJSON: xrplSweepTestPolicies,
		},
		deps: Deps{DB: db},
	}
	history := composedXRPLHistoryLane(t, db, chain, networkID)

	// FIRST the positive control. Without it a guard that refused unconditionally
	// would pass the assertion below while breaking every valid deployment.
	worker, err := chain.buildSweepWorker(networkID, history)
	if err != nil || worker == nil {
		t.Fatalf("the policed native asset did not compose a lane: worker=%v err=%v",
			worker, err)
	}

	// A DIFFERENT account from the deposit wallet: an IOU's identity is its
	// currency AND its issuer, and reusing the wallet address would leave the test
	// unable to tell a key built from the issuer apart from one built from anything
	// else on the network.
	assetKey := operatorEnableUnpolicedXRPLIOU(
		t, db, networkID, "USD", "rPT1Sjq2YGrBMTttX4GZHjKu9dyfzbpAYe")

	_, err = chain.buildSweepWorker(networkID, history)
	if err == nil {
		t.Fatal("an IOU with sweep_enabled that XRPL_SWEEP_POLICIES_JSON does not " +
			"name composed a lane anyway; the merchant API would advertise " +
			"consolidation the planner can never perform")
	}
	// Naming the asset matters: the operator's remedy is either to add THAT asset
	// to the policy or to withdraw THAT gate, and an error that says only
	// "misconfigured" leaves them to find which of their tokens it is.
	if !strings.Contains(err.Error(), assetKey) {
		t.Fatalf("the refusal does not name the offending asset %q: %v", assetKey, err)
	}
	if !strings.Contains(err.Error(), "XRPL_SWEEP_POLICIES_JSON") {
		t.Fatalf("the refusal does not name the setting to fix: %v", err)
	}

	// And the remedy works: withdrawing the gate restores the lane. Without this
	// the test would pass against a guard that refuses forever once any IOU has
	// ever been admitted.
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

// operatorEnableUnpolicedXRPLIOU admits an issued currency and turns its sweep
// gate on, using the two real ops commands rather than an UPDATE. It returns the
// asset key the admission derived, which is what the refusal must name.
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
	// The issuer must be approved before any of its currencies can be admitted —
	// two issuers' "USD" are different money, so the schema refuses an admission
	// naming an unapproved account. Done through the real command for the same
	// reason as the two below.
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
		Deposit: false, Sweep: true,
		Operator: "composition-test-operator", Reason: "operator believed it sweeps",
		VerificationSource: "test",
	}); err != nil {
		t.Fatalf("fiatless enable-asset -sweep failed: %v", err)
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

// composedXRPLHistoryLane composes the bounded history lane where the runtime
// composes it, and hands back the activation hook the sweep gate reads. It is
// the same call Provision makes, so a lane that stopped composing here would
// stop composing in production too.
func composedXRPLHistoryLane(
	t *testing.T, db *gorm.DB, chain *xrplChain, networkID uuid.UUID,
) walletallocation.ActivationHook {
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
	if assets.History == nil {
		t.Fatal("the XRPL runtime composed no history lane")
	}
	return assets.History.Activation
}
