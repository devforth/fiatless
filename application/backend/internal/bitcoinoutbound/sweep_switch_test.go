package bitcoinoutbound

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/apiauth"
	"github.com/devforth/fiatless/application/backend/internal/reqctx"
	"github.com/devforth/fiatless/application/backend/internal/routes"
	"github.com/devforth/fiatless/application/backend/internal/routes/sweeps"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// What app/chains' bitcoinSweepOpener does: the console's Sweep now, past the switch.
type sweepNow struct {
	worker   *Worker
	network  SweepNetwork
	settings SweepSettings
}

func (o sweepNow) QueueSessionsNow(ctx context.Context, _ uuid.UUID) error {
	return o.worker.OpenSweepNow(ctx, o.network, o.settings)
}

// The network page's answers for a lane with no policy rows or sessions of its own, read as the backend's role.
func TestTheNetworkPageReadsBitcoinsMinimumItsRunsAndItsLastSweep(t *testing.T) {
	fixture := newOutboundFixture(t)
	fixture.fundDeposit(t, 21, strings.Repeat("a1", 32), 0, 400_000)
	fixture.fundDeposit(t, 22, strings.Repeat("b2", 32), 0, 600_000)
	settings := fixture.sweepSettings()
	worker := fixture.sweepWorker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10})
	ctx := context.Background()
	id := fixture.blockchainID.String()

	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		router := routes.NewRouter()
		sweeps.NewHandler(runtime, map[uuid.UUID]sweeps.SessionOpener{
			fixture.blockchainID: sweepNow{worker: worker, network: fixture.sweepNetwork(), settings: settings},
		}, map[uuid.UUID]string{fixture.blockchainID: "0.001"}).Register(router)
		digest := sha256.Sum256([]byte("console-secret"))
		verifier, err := apiauth.NewVerifier(`[{"id":"console","sha256":"` + hex.EncodeToString(digest[:]) +
			`","scopes":["admin:sweep"]}]`)
		if err != nil {
			t.Fatal(err)
		}
		principal, _ := verifier.Authenticate("console-secret")
		call := func(method, path, body string) map[string]any {
			t.Helper()
			request := httptest.NewRequest(method, path, strings.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			request = request.WithContext(reqctx.WithRequestID(apiauth.WithPrincipal(request.Context(), principal), "btc"))
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			var decoded map[string]any
			if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil || response.Code != http.StatusOK {
				t.Fatalf("%s %s: %d %s", method, path, response.Code, response.Body.String())
			}
			return decoded
		}

		state := call(http.MethodGet, "/api/v1/sweeps/assets?network_id="+id, "")
		if state["opens_now"] != true || state["lane_enabled"] != true || state["auto_sweep"] != true ||
			state["last_sweep_at"] != nil {
			t.Fatalf("before any sweep the page reads %v", state)
		}
		native := state["assets"].([]any)[0].(map[string]any)
		if native["standard"] != "native" || native["minimum_sweep_amount"] != "0.001" || native["source"] != "default" {
			t.Fatalf("the native reads %v, want the lane's own minimum", native)
		}

		off := call(http.MethodPost, "/api/v1/sweeps/networks/"+id, `{"enabled":false,"reason":"fee spike"}`)
		if off["auto_sweep"] != false {
			t.Fatalf("turn off: %v", off)
		}
		opened := call(http.MethodPost, "/api/v1/sweeps/sessions", `{"network_id":"`+id+`"}`)
		run := fixture.scalar(t, `SELECT id::text FROM bitcoin_sweep_runs WHERE blockchain_id = ? AND status = 'queued'`,
			fixture.blockchainID)
		if queued, _ := opened["queued"].([]any); len(queued) != 1 || queued[0] != run ||
			len(opened["reasons"].([]any)) != 0 {
			t.Fatalf("Sweep now with auto sweep off answered %v, want the run it opened, %s", opened, run)
		}

		if err := worker.SweepNext(ctx, settings); err != nil {
			t.Fatalf("run the sweep: %v", err)
		}
		txid := fixture.scalar(t, `SELECT txid FROM bitcoin_sweep_intents WHERE blockchain_id = ?`, fixture.blockchainID)
		fixture.observeDetected(t, txid)
		if err := worker.LinkSweeps(ctx, settings); err != nil {
			t.Fatalf("link: %v", err)
		}
		reservation := fixture.scalar(t, `SELECT reservation_id::text FROM bitcoin_sweep_runs WHERE blockchain_id = ?`,
			fixture.blockchainID)
		mustExec(t, fixture.db, `
			UPDATE bitcoin_utxos
			   SET status = 'spent', spent_by_reservation_id = reserved_by_reservation_id,
			       reserved_by_reservation_id = NULL, spent_by_txid = ?, spent_at = clock_timestamp(),
			       updated_at = clock_timestamp()
			 WHERE reserved_by_reservation_id = ?::uuid`, txid, reservation)
		mustExec(t, fixture.db, `
			UPDATE bitcoin_utxo_reservations
			   SET status = 'consumed', terminal_at = clock_timestamp(), lease_owner = NULL, lease_acquired_at = NULL,
			       lease_expires_at = NULL, updated_at = clock_timestamp()
			 WHERE id = ?::uuid`, reservation)
		if err := worker.SettleSweeps(ctx, settings); err != nil {
			t.Fatalf("settle: %v", err)
		}

		var settledAt time.Time
		if err := fixture.db.Raw(`SELECT updated_at FROM bitcoin_sweep_runs WHERE status = 'confirmed'`).
			Scan(&settledAt).Error; err != nil || settledAt.IsZero() {
			t.Fatalf("the run never confirmed (%v)", err)
		}
		state = call(http.MethodGet, "/api/v1/sweeps/assets?network_id="+id, "")
		last, err := time.Parse(time.RFC3339Nano, state["last_sweep_at"].(string))
		if err != nil || !last.Equal(settledAt) || state["auto_sweep"] != false {
			t.Fatalf("after the sweep the page reads %v, want its confirmed run's %v and auto sweep off", state, settledAt)
		}
		listed := call(http.MethodGet, "/api/v1/sweeps?network_id="+id, "")["sweeps"].([]any)
		if len(listed) != 1 {
			t.Fatalf("the page lists %v, want the one run", listed)
		}
		// 400,000 + 600,000 sat in: the treasury's share and the fee, in BTC; no person's or worker's name.
		var signed struct {
			Treasury string `gorm:"column:treasury"`
			Fee      string `gorm:"column:fee"`
		}
		if err := fixture.db.Raw(`
			SELECT trim_scale(treasury_sat / 100000000.0)::text AS treasury, trim_scale(fee_sat / 100000000.0)::text AS fee
			  FROM bitcoin_sweep_intents WHERE txid = ? AND treasury_sat + fee_sat = 1000000`, txid).
			Scan(&signed).Error; err != nil || signed.Treasury == "" {
			t.Fatalf("read the signed consolidation: %+v (%v)", signed, err)
		}
		listedRun := listed[0].(map[string]any)
		if listedRun["id"] != run || listedRun["kind"] != "consolidation" || listedRun["status"] != "confirmed" ||
			listedRun["completed_at"] == nil || listedRun["tx_hash"] != txid || listedRun["amount"] != signed.Treasury ||
			listedRun["fee"] != signed.Fee || listedRun["source_address"] != nil ||
			listedRun["destination_address"] != fixture.treasury || listedRun["symbol"] != "BTC" {
			t.Fatalf("the run reads %v, want it confirmed with its signed amounts %+v", listedRun, signed)
		}
		if _, named := listedRun["created_by"]; named {
			t.Fatalf("the run names its opener: %v", listedRun)
		}
		// The lane keeps its own minimum, so turning it on names nothing to set.
		on := call(http.MethodPost, "/api/v1/sweeps/networks/"+id, `{"enabled":true,"reason":"fees are back"}`)
		if needs, _ := on["needs_minimum"].([]any); on["auto_sweep"] != true || needs == nil || len(needs) != 0 {
			t.Fatalf("turn on: %v, want auto sweep on and nothing named as needing a minimum", on)
		}
	})
}

func (f *outboundFixture) setAutoSweep(t *testing.T, enabled bool) {
	t.Helper()
	mustExec(t, f.db, `
		INSERT INTO chain_sweep_switches (blockchain_id, enabled, changed_by, change_reason)
		VALUES (?, ?, 'operator:console', 'auto sweep test')
		ON CONFLICT (blockchain_id) DO UPDATE SET enabled = EXCLUDED.enabled, updated_at = clock_timestamp()`,
		f.blockchainID, enabled)
}

func (f *outboundFixture) runsInFlight(t *testing.T) string {
	t.Helper()
	return f.scalar(t, `
		SELECT count(*)::text FROM bitcoin_sweep_runs
		 WHERE blockchain_id = ? AND status IN ('queued', 'signing', 'broadcast')`, f.blockchainID)
}

// The scheduled open reads the switch each run; a person's Sweep now opens past it.
func TestAScheduledOpenWaitsWhileAutoSweepIsOffAndSweepNowDoesNot(t *testing.T) {
	t.Parallel()
	fixture := newOutboundFixture(t)
	fixture.fundDeposit(t, 21, strings.Repeat("a1", 32), 0, 400_000)
	worker := fixture.sweepWorker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10})
	ctx := context.Background()

	if err := worker.OpenSweep(ctx, fixture.sweepNetwork(), fixture.sweepSettings()); err != nil ||
		worker.AutoSweepOff() || fixture.runsInFlight(t) != "1" {
		t.Fatalf("with no switch row: err=%v off=%t runs=%s, want one run", err, worker.AutoSweepOff(),
			fixture.runsInFlight(t))
	}
	mustExec(t, fixture.db, `DELETE FROM bitcoin_sweep_runs WHERE blockchain_id = ?`, fixture.blockchainID)

	fixture.setAutoSweep(t, false)
	for tick := 0; tick < 2; tick++ {
		if err := worker.OpenSweep(ctx, fixture.sweepNetwork(), fixture.sweepSettings()); err != nil {
			t.Fatalf("scheduled open %d while off: %v", tick, err)
		}
	}
	if got := fixture.runsInFlight(t); got != "0" || !worker.AutoSweepOff() {
		t.Fatalf("while off the scheduled open left %s runs (off=%t)", got, worker.AutoSweepOff())
	}
	if err := worker.OpenSweepNow(ctx, fixture.sweepNetwork(), fixture.sweepSettings()); err != nil {
		t.Fatalf("Sweep now while off: %v", err)
	}
	if got := fixture.runsInFlight(t); got != "1" {
		t.Fatalf("Sweep now while off left %s runs, want 1", got)
	}

	fixture.setAutoSweep(t, true)
	if err := worker.OpenSweep(ctx, fixture.sweepNetwork(), fixture.sweepSettings()); err != nil ||
		worker.AutoSweepOff() || fixture.runsInFlight(t) != "1" {
		t.Fatalf("back on: err=%v off=%t runs=%s, want the one run", err, worker.AutoSweepOff(), fixture.runsInFlight(t))
	}
}

// The open asks at the lane's poll and the network's interval paces it: a fixed 15-minute tick would hold a shorter one.
func TestTheScheduledOpenPollsAndTheNetworksIntervalPacesIt(t *testing.T) {
	t.Parallel()
	for _, task := range (&Worker{}).SweepTasks(SweepNetwork{}, SweepSettings{}) {
		if task.Name == "canonical-bitcoin-sweep-open" && *task.CycleDelay != sweepPollInterval {
			t.Fatalf("the open ticks every %s, want the lane's %s poll", *task.CycleDelay, sweepPollInterval)
		}
	}
}

// SWEEP-INTERVAL: the scheduled open waits until the newest run started the network's interval ago; Sweep now does not.
func TestAScheduledOpenWaitsOutTheIntervalAndSweepNowDoesNot(t *testing.T) {
	t.Parallel()
	fixture := newOutboundFixture(t)
	fixture.fundDeposit(t, 21, strings.Repeat("a1", 32), 0, 400_000)
	worker := fixture.sweepWorker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10})
	ctx := context.Background()
	pace := func(minutes any) {
		t.Helper()
		mustExec(t, fixture.db, `
			INSERT INTO chain_sweep_switches (blockchain_id, enabled, interval_minutes, changed_by, change_reason)
			VALUES (?, true, ?, 'interval-test', 'pace')
			ON CONFLICT (blockchain_id) DO UPDATE SET interval_minutes = EXCLUDED.interval_minutes`,
			fixture.blockchainID, minutes)
	}
	// A finished run half an hour old: the next scheduled open would otherwise go at once.
	mustExec(t, fixture.db, `
		INSERT INTO bitcoin_sweep_runs (
			id, blockchain_id, chain_asset_id, status, treasury_address, next_attempt_at, created_by, created_at,
			updated_at, failure_code)
		VALUES (?, ?, ?, 'failed', ?, NULL, 'interval-test', clock_timestamp() - interval '30 minutes',
		        clock_timestamp() - interval '30 minutes', 'attempts_exhausted')`,
		uuid.New(), fixture.blockchainID, fixture.assetID, fixture.treasury)

	pace(60)
	if err := worker.OpenSweep(ctx, fixture.sweepNetwork(), fixture.sweepSettings()); err != nil ||
		fixture.runsInFlight(t) != "0" {
		t.Fatalf("an hour's interval over a run 30 minutes old: err=%v runs=%s, want it held", err,
			fixture.runsInFlight(t))
	}
	pace(20)
	if err := worker.OpenSweep(ctx, fixture.sweepNetwork(), fixture.sweepSettings()); err != nil ||
		fixture.runsInFlight(t) != "1" {
		t.Fatalf("a 20-minute interval at the next open: err=%v runs=%s, want one run", err, fixture.runsInFlight(t))
	}
	mustExec(t, fixture.db, `DELETE FROM bitcoin_sweep_runs WHERE blockchain_id = ? AND created_by <> 'interval-test'`,
		fixture.blockchainID)
	pace(60)
	if err := worker.OpenSweepNow(ctx, fixture.sweepNetwork(), fixture.sweepSettings()); err != nil || fixture.runsInFlight(t) != "1" {
		t.Fatalf("Sweep now under the interval: err=%v runs=%s, want one run", err, fixture.runsInFlight(t))
	}
}

// The scheduled open holds its run uncommitted; Sweep now must wait on the one-run index, then open nothing, and the
// single run spends each coin once.
func TestSweepNowRacingTheScheduledOpenLeavesOneRunThatSpendsEachCoinOnce(t *testing.T) {
	fixture := newOutboundFixture(t)
	fixture.fundDeposit(t, 21, strings.Repeat("a1", 32), 0, 400_000)
	fixture.fundDeposit(t, 22, strings.Repeat("b2", 32), 0, 600_000)
	node := &stubNode{outcome: SendAccepted}
	worker := fixture.sweepWorker(t, node, &stubFees{rate: 10})
	ctx := context.Background()

	scheduled := fixture.db.Begin()
	defer scheduled.Rollback()
	mustExec(t, scheduled, `
		INSERT INTO bitcoin_sweep_runs (
			id, blockchain_id, chain_asset_id, status, treasury_address, next_attempt_at, created_by)
		VALUES (?, ?, ?, 'queued', ?, clock_timestamp(), 'scheduled-open')`,
		uuid.New(), fixture.blockchainID, fixture.assetID, fixture.treasury)

	result := make(chan error, 1)
	go func() { result <- worker.OpenSweepNow(ctx, fixture.sweepNetwork(), fixture.sweepSettings()) }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int64
		if err := fixture.db.Raw(`
			SELECT count(*) FROM pg_stat_activity
			 WHERE wait_event_type = 'Lock' AND datname = current_database()
			   AND query ILIKE '%INSERT INTO bitcoin_sweep_runs%'`).Scan(&waiting).Error; err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		select {
		case err := <-result:
			t.Fatalf("Sweep now did not wait for the scheduled open: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("Sweep now never blocked on the scheduled open's run")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := scheduled.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Fatalf("Sweep now after the scheduled open committed: %v", err)
	}
	if got := fixture.runsInFlight(t); got != "1" {
		t.Fatalf("%s runs in flight, want the scheduled one alone", got)
	}
	for run := 0; run < 2; run++ {
		if err := worker.SweepNext(ctx, fixture.sweepSettings()); err != nil {
			t.Fatalf("sweep %d: %v", run, err)
		}
	}
	if node.calls != 1 || fixture.scalar(t, `SELECT count(*)::text FROM bitcoin_sweep_intents WHERE blockchain_id = ?`,
		fixture.blockchainID) != "1" {
		t.Fatalf("%d sends, want one transaction gathering the coins", node.calls)
	}
	if got := fixture.scalar(t, `
		SELECT count(*)::text FROM bitcoin_utxos WHERE blockchain_id = ? AND status = 'reserved'`,
		fixture.blockchainID); got != "2" {
		t.Fatalf("%s coins reserved, want each deposit coin once", got)
	}
}
