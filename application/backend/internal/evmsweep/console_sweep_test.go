package evmsweep_test

// The console's "sweep now" and per-asset policy, driven against the real Tron
// lane fixture. The property under test is that the console adds no second
// way to open a session: what it opens is the row the tick would have opened,
// under every gate the tick applies, and never a second one for an asset.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"fiatless/internal/apiauth"
	"fiatless/internal/evmsweep"
	"fiatless/internal/reqctx"
	"fiatless/internal/routes"
	"fiatless/internal/routes/sweeps"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

type consoleSweepHarness struct {
	*evmsweep.ConsoleSweepFixture
	router *routes.Router
}

// newConsoleSweepHarness mounts the sweep routes over the fixture's lane. The
// opener map is the shape server/router.go builds from
// chains.CollectSweepSessionOpeners: the worker itself, under its network.
func newConsoleSweepHarness(t *testing.T, laneEnabled bool) *consoleSweepHarness {
	t.Helper()
	fixture := evmsweep.NewConsoleSweepFixture(t)
	openers := map[uuid.UUID]sweeps.SessionOpener{}
	if laneEnabled {
		openers[fixture.NetworkID] = fixture.Worker
	}
	router := routes.NewRouter()
	sweeps.NewHandler(fixture.DB, openers).Register(router)
	return &consoleSweepHarness{ConsoleSweepFixture: fixture, router: router}
}

// newRequest authenticates as the console's service key, the way authorizeAPI
// would have: the routes are mounted bare here, so the principal is attached
// by hand.
func (h *consoleSweepHarness) newRequest(t *testing.T, method, path, body string) *http.Request {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	digest := sha256.Sum256([]byte("console-sweep-secret"))
	verifier, err := apiauth.NewVerifier(fmt.Sprintf(
		`[{"id":"console","sha256":%q,"scopes":["admin:sweep"]}]`,
		hex.EncodeToString(digest[:])))
	if err != nil {
		t.Fatal(err)
	}
	principal, ok := verifier.Authenticate("console-sweep-secret")
	if !ok {
		t.Fatal("authenticate the console principal")
	}
	ctx := reqctx.WithRequestID(apiauth.WithPrincipal(request.Context(), principal), "console-sweep")
	return request.WithContext(ctx)
}

// serve never touches t, so the race test can call it from a goroutine.
func (h *consoleSweepHarness) serve(request *http.Request) (int, map[string]any, error) {
	response := httptest.NewRecorder()
	h.router.ServeHTTP(response, request)
	decoded := map[string]any{}
	if response.Body.Len() > 0 {
		if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil {
			return response.Code, nil, fmt.Errorf(
				"response %d is not JSON: %s", response.Code, response.Body.String())
		}
	}
	return response.Code, decoded, nil
}

func (h *consoleSweepHarness) do(t *testing.T, method, path, body string) (int, map[string]any) {
	t.Helper()
	status, decoded, err := h.serve(h.newRequest(t, method, path, body))
	if err != nil {
		t.Fatal(err)
	}
	return status, decoded
}

func (h *consoleSweepHarness) openNow(t *testing.T) (int, map[string]any) {
	t.Helper()
	return h.do(t, http.MethodPost, "/api/v1/sweeps/sessions",
		fmt.Sprintf(`{"network_id":%q}`, h.NetworkID))
}

func (h *consoleSweepHarness) sessionCount(t *testing.T) int64 {
	t.Helper()
	var count int64
	if err := h.DB.Raw(`SELECT count(*) FROM evm_sweep_sessions WHERE blockchain_id = ?`,
		h.NetworkID).Scan(&count).Error; err != nil {
		t.Fatal(err)
	}
	return count
}

func sessionIDs(t *testing.T, body map[string]any) []string {
	t.Helper()
	raw, ok := body["sessions"].([]any)
	if !ok {
		t.Fatalf("response carries no sessions list: %v", body)
	}
	ids := make([]string, 0, len(raw))
	for _, entry := range raw {
		session, ok := entry.(map[string]any)
		if !ok {
			t.Fatalf("session entry is not an object: %v", entry)
		}
		ids = append(ids, session["id"].(string))
	}
	return ids
}

// sessionShape is every column of a session that does not vary between two
// openings of the same (network, asset): identity, pinned policy and
// treasury, bounds, ownership. Timestamps, ids and the request token differ by
// construction; the cancellation columns differ because the test cancels one.
type sessionShape struct {
	BlockchainID      uuid.UUID `gorm:"column:blockchain_id"`
	ChainAssetID      uuid.UUID `gorm:"column:chain_asset_id"`
	AllowlistRevision int64     `gorm:"column:allowlist_revision"`
	SweepPolicyDigest string    `gorm:"column:sweep_policy_digest"`
	TreasuryAddress   string    `gorm:"column:treasury_address"`
	PlanningCursor    *string   `gorm:"column:planning_cursor"`
	LeaseOwner        *string   `gorm:"column:lease_owner"`
	AttemptCount      int       `gorm:"column:attempt_count"`
	MaxAttempts       int       `gorm:"column:max_attempts"`
	FailureCode       *string   `gorm:"column:failure_code"`
	CreatedBy         string    `gorm:"column:created_by"`
	Metadata          string    `gorm:"column:metadata"`
}

func (h *consoleSweepHarness) shape(t *testing.T, sessionID string) sessionShape {
	t.Helper()
	var found sessionShape
	result := h.DB.Raw(`
		SELECT blockchain_id, chain_asset_id, allowlist_revision,
		       sweep_policy_digest, treasury_address, planning_cursor::text,
		       lease_owner, attempt_count, max_attempts, failure_code, created_by,
		       metadata::text AS metadata
		  FROM evm_sweep_sessions WHERE id = ?`, sessionID).Scan(&found)
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("load session %s: rows=%d err=%v", sessionID, result.RowsAffected, result.Error)
	}
	return found
}

// TestConsoleOpensTheRowTheTickWouldHaveOpened: the tick opens one; it is
// cancelled so the asset is free again; the console opens the next. Column for
// column the two are the same session, because they came from the same code.
func TestConsoleOpensTheRowTheTickWouldHaveOpened(t *testing.T) {
	h := newConsoleSweepHarness(t, true)
	ctx := context.Background()

	if err := h.Worker.QueueSessions(ctx); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if got := h.sessionCount(t); got != 1 {
		t.Fatalf("the tick opened %d sessions, want 1", got)
	}
	var tick struct {
		ID     uuid.UUID `gorm:"column:id"`
		Status string    `gorm:"column:status"`
	}
	if err := h.DB.Raw(`SELECT id, status FROM evm_sweep_sessions WHERE blockchain_id = ?`,
		h.NetworkID).Scan(&tick).Error; err != nil {
		t.Fatal(err)
	}
	tickShape := h.shape(t, tick.ID.String())
	// Cancelling is the one pre-sign transition the schema allows a queued
	// session, and it frees uq_evm_sweep_sessions_active_asset for the asset.
	testutil.MustExec(t, h.DB, `
		UPDATE evm_sweep_sessions
		   SET status = 'cancelled', cancelled_by = 'test', cancelled_at = now(),
		       cancel_reason_code = 'cancelled_before_sign', updated_at = now()
		 WHERE id = ?`, tick.ID)

	status, body := h.openNow(t)
	if status != http.StatusOK {
		t.Fatalf("console open status = %d, body=%v", status, body)
	}
	ids := sessionIDs(t, body)
	if len(ids) != 1 || ids[0] == tick.ID.String() {
		t.Fatalf("console opened %v, want one new session", ids)
	}
	if body["network_id"] != h.NetworkID.String() {
		t.Fatalf("network_id = %v", body["network_id"])
	}
	consoleShape := h.shape(t, ids[0])
	if consoleShape != tickShape {
		t.Fatalf("the console's session differs from the tick's:\n console=%+v\n tick=%+v",
			consoleShape, tickShape)
	}
	// Both carry the lane's own owner: the console is not a second creator.
	if consoleShape.CreatedBy != h.Owner || consoleShape.TreasuryAddress != h.Treasury ||
		consoleShape.ChainAssetID != h.NativeAsset || consoleShape.MaxAttempts != 20 {
		t.Fatalf("session shape = %+v", consoleShape)
	}
	session := body["sessions"].([]any)[0].(map[string]any)
	if session["state"] != string(tick.Status) || session["opened_at"] == nil ||
		session["completed_at"] != nil {
		t.Fatalf("session view = %v", session)
	}
	if got := h.sessionCount(t); got != 2 {
		t.Fatalf("%d sessions, want the cancelled one and the console's", got)
	}
}

// TestConsoleReturnsTheOpenSessionInsteadOfASecond: pressing the button twice
// answers the same session; the tick afterwards recognises it as its own.
func TestConsoleReturnsTheOpenSessionInsteadOfASecond(t *testing.T) {
	h := newConsoleSweepHarness(t, true)

	status, first := h.openNow(t)
	if status != http.StatusOK {
		t.Fatalf("first open status = %d, body=%v", status, first)
	}
	status, second := h.openNow(t)
	if status != http.StatusOK {
		t.Fatalf("second open status = %d, body=%v", status, second)
	}
	firstIDs, secondIDs := sessionIDs(t, first), sessionIDs(t, second)
	if len(firstIDs) != 1 || len(secondIDs) != 1 || firstIDs[0] != secondIDs[0] {
		t.Fatalf("two opens answered %v and %v, want the same single session", firstIDs, secondIDs)
	}
	if err := h.Worker.QueueSessions(context.Background()); err != nil {
		t.Fatalf("tick after the console: %v", err)
	}
	if got := h.sessionCount(t); got != 1 {
		t.Fatalf("%d sessions after two console opens and a tick, want 1", got)
	}
}

// TestConsoleRacingTheTickOpensOneSession holds the tick's insert uncommitted
// while the console runs, so the console's own insert has to wait on the
// partial unique index and lose. Without the held transaction the two would
// never overlap and the test would pass on any code.
func TestConsoleRacingTheTickOpensOneSession(t *testing.T) {
	h := newConsoleSweepHarness(t, true)

	held := h.DB.Begin()
	if held.Error != nil {
		t.Fatal(held.Error)
	}
	defer held.Rollback()
	heldID := uuid.New()
	if err := held.Exec(`LOCK TABLE evm_sweep_sessions IN ROW EXCLUSIVE MODE`).Error; err != nil {
		t.Fatal(err)
	}
	if err := held.Exec(`
		INSERT INTO evm_sweep_sessions (
			id, blockchain_id, chain_asset_id, request_token,
			allowlist_revision, sweep_policy_digest, treasury_address,
			planning_cutoff_at, status, created_by, created_at, updated_at
		) VALUES (?, ?, ?, ?, 1, 'held-by-the-tick', ?, now(), 'queued', ?, now(), now())`,
		heldID, h.NetworkID, h.NativeAsset, uuid.New(), h.Treasury, h.Owner,
	).Error; err != nil {
		t.Fatalf("hold the tick's session uncommitted: %v", err)
	}

	type outcome struct {
		status int
		body   map[string]any
		err    error
	}
	done := make(chan outcome, 1)
	request := h.newRequest(t, http.MethodPost, "/api/v1/sweeps/sessions",
		fmt.Sprintf(`{"network_id":%q}`, h.NetworkID))
	go func() {
		status, body, err := h.serve(request)
		done <- outcome{status: status, body: body, err: err}
	}()

	// The console must actually be blocked on the held row before it is
	// released, or the race was never a race.
	deadline := time.Now().Add(15 * time.Second)
	for {
		var waiting int64
		if err := h.DB.Raw(`
			SELECT count(*) FROM pg_stat_activity
			 WHERE datname = current_database() AND wait_event_type = 'Lock'
			   AND query ILIKE '%evm_sweep_sessions%'`).Scan(&waiting).Error; err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		select {
		case result := <-done:
			t.Fatalf("the console answered %d before the tick's row was released: %v",
				result.status, result.body)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the console never blocked on the tick's uncommitted session")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := held.Commit().Error; err != nil {
		t.Fatal(err)
	}

	result := <-done
	if result.err != nil {
		t.Fatal(result.err)
	}
	if result.status != http.StatusOK {
		t.Fatalf("console status after the race = %d, body=%v", result.status, result.body)
	}
	ids := sessionIDs(t, result.body)
	if len(ids) != 1 || ids[0] != heldID.String() {
		t.Fatalf("console answered %v, want only the tick's session %s", ids, heldID)
	}
	if got := h.sessionCount(t); got != 1 {
		t.Fatalf("%d sessions after the race, want 1", got)
	}
}

// TestConsoleRefusesWithAReasonAnOperatorCanActOn: each 409 reason on its own
// fixture, and every one leaves no session behind.
func TestConsoleRefusesWithAReasonAnOperatorCanActOn(t *testing.T) {
	cases := []struct {
		name, reason string
		laneEnabled  bool
		arrange      func(t *testing.T, h *consoleSweepHarness)
	}{
		{name: "lane disabled", reason: "lane_disabled", laneEnabled: false,
			arrange: func(*testing.T, *consoleSweepHarness) {}},
		{name: "no sweepable assets", reason: "no_sweepable_assets", laneEnabled: true,
			arrange: func(t *testing.T, h *consoleSweepHarness) {
				testutil.MustExec(t, h.DB, `
					UPDATE chain_asset_states SET sweep_enabled = false
					 WHERE blockchain_id = ?`, h.NetworkID)
			}},
		// no_deposit_wallets has no case here. It used to be arranged by suspending
		// the project; with one project that switch is gone, and the schema refuses
		// every other arrangement on purpose -- an allocated deposit wallet's
		// identity is immutable and its requested assets cannot be deleted. The
		// reason is still live and still reachable on a network that never had a
		// wallet, which needs a fixture this harness does not build.
		{name: "history incomplete", reason: "history_incomplete", laneEnabled: true,
			arrange: func(t *testing.T, h *consoleSweepHarness) {
				testutil.MustExec(t, h.DB, `
					UPDATE deposit_wallets
					   SET history_sync_status = 'pending', history_sync_completed_at = NULL
					 WHERE id = ?`, h.DepositID)
			}},
		{name: "policy not ready", reason: "policy_not_ready", laneEnabled: true,
			arrange: func(t *testing.T, h *consoleSweepHarness) {
				// The wallet qualifies; QueueSession itself refuses a stale checkpoint.
				testutil.MustExec(t, h.DB, `
					UPDATE chain_sync_checkpoints SET scanner_stale = true
					 WHERE blockchain_id = ?`, h.NetworkID)
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newConsoleSweepHarness(t, tc.laneEnabled)
			tc.arrange(t, h)
			status, body := h.openNow(t)
			if status != http.StatusConflict {
				t.Fatalf("status = %d, want 409; body=%v", status, body)
			}
			if body["reason"] != tc.reason {
				t.Fatalf("reason = %v, want %s (%v)", body["reason"], tc.reason, body["message"])
			}
			if message, _ := body["message"].(string); message == "" {
				t.Fatalf("a refusal without a sentence the operator can act on: %v", body)
			}
			if got := h.sessionCount(t); got != 0 {
				t.Fatalf("a refused open left %d sessions behind", got)
			}
		})
	}

	t.Run("unknown network", func(t *testing.T) {
		h := newConsoleSweepHarness(t, true)
		status, body := h.do(t, http.MethodPost, "/api/v1/sweeps/sessions",
			fmt.Sprintf(`{"network_id":%q}`, uuid.New()))
		if status != http.StatusNotFound {
			t.Fatalf("status = %d, want 404; body=%v", status, body)
		}
	})
}

// TestConsoleListsSessionsWithItemCounts: the read the console renders, after
// the lane's planner has enrolled the wallet into the console's session.
func TestConsoleListsSessionsWithItemCounts(t *testing.T) {
	h := newConsoleSweepHarness(t, true)
	ctx := context.Background()

	status, body := h.openNow(t)
	if status != http.StatusOK {
		t.Fatalf("open status = %d, body=%v", status, body)
	}
	lease, err := h.Store.ClaimPlanningForNetworks(ctx, "console-planner", time.Minute,
		[]uuid.UUID{h.NetworkID})
	if err != nil || lease == nil {
		t.Fatalf("claim planning: lease=%v err=%v", lease, err)
	}
	if _, err := h.Store.AdvancePlanningPage(ctx, *lease, 50); err != nil {
		t.Fatalf("advance planning: %v", err)
	}

	status, listed := h.do(t, http.MethodGet,
		"/api/v1/sweeps/sessions?network_id="+h.NetworkID.String(), "")
	if status != http.StatusOK {
		t.Fatalf("list status = %d, body=%v", status, listed)
	}
	sessions := listed["sessions"].([]any)
	if len(sessions) != 1 {
		t.Fatalf("listed %d sessions, want 1", len(sessions))
	}
	session := sessions[0].(map[string]any)
	if session["id"] != sessionIDs(t, body)[0] || session["state"] != "planned" ||
		session["items_total"] != float64(1) || session["items_queued"] != float64(1) ||
		session["asset_key"] != "native" || session["standard"] != "native" {
		t.Fatalf("listed session = %v", session)
	}

	status, body = h.do(t, http.MethodGet, "/api/v1/sweeps/sessions", "")
	if status != http.StatusBadRequest {
		t.Fatalf("list without a network: status = %d, body=%v", status, body)
	}
}

// TestConsoleSetsThePolicyTheTickReads: removing the policy stops the very next
// tick and setting it opens again. The lane's thresholds are its own, loaded at
// composition, so only the capability moves here. Refusals are named.
func TestConsoleSetsThePolicyTheTickReads(t *testing.T) {
	h := newConsoleSweepHarness(t, true)
	assetPath := "/api/v1/sweeps/assets/" + h.NativeAsset.String()
	const setBody = `{"sweep_enabled":true,"minimum_sweep_amount":"10.0","reason":"consolidate TRX above 10"}`

	status, policy := h.do(t, http.MethodPost, assetPath, setBody)
	if status != http.StatusOK || policy["sweep_enabled"] != true ||
		policy["minimum_sweep_amount"] != "10" || policy["retain_amount"] != "0" ||
		policy["chain_asset_id"] != h.NativeAsset.String() || policy["audit_event_id"] == nil {
		t.Fatalf("set status = %d, body=%v", status, policy)
	}
	status, listed := h.do(t, http.MethodGet,
		"/api/v1/sweeps/assets?network_id="+h.NetworkID.String(), "")
	if status != http.StatusOK || listed["lane_enabled"] != true {
		t.Fatalf("assets status = %d, body=%v", status, listed)
	}
	assets := listed["assets"].([]any)
	if len(assets) != 1 {
		t.Fatalf("listed %d assets, want the native one", len(assets))
	}
	if asset := assets[0].(map[string]any); asset["id"] != h.NativeAsset.String() ||
		asset["sweep_enabled"] != true || asset["minimum_sweep_amount"] != "10" ||
		asset["retain_amount"] != "0" || asset["state"] != "active" || asset["symbol"] != "TRX" {
		t.Fatalf("asset = %v", asset)
	}

	status, removed := h.do(t, http.MethodPost, assetPath,
		`{"sweep_enabled":false,"reason":"pause TRX consolidation during the fee spike"}`)
	if status != http.StatusOK || removed["sweep_enabled"] != false ||
		removed["minimum_sweep_amount"] != nil || removed["audit_event_id"] == nil {
		t.Fatalf("remove status = %d, body=%v", status, removed)
	}
	var audited struct {
		Count  int64  `gorm:"column:count"`
		Reason string `gorm:"column:reason"`
		Actor  string `gorm:"column:actor"`
	}
	if err := h.DB.Raw(`
		SELECT count(*) AS count, max(metadata->>'reason') AS reason, max(actor_id) AS actor
		  FROM audit_events
		 WHERE action = 'chain_asset.sweep_policy_removed' AND target_id = ?
		   AND before_state->>'minimum_sweep_amount' = '10'
		   AND after_state->>'sweep_enabled' = 'false'`,
		h.NativeAsset.String()).Scan(&audited).Error; err != nil {
		t.Fatal(err)
	}
	if audited.Count != 1 || audited.Reason != "pause TRX consolidation during the fee spike" ||
		audited.Actor != "operator:console" {
		t.Fatalf("audit evidence = %+v", audited)
	}
	status, body := h.do(t, http.MethodPost, assetPath, `{"sweep_enabled":false,"reason":"again"}`)
	if status != http.StatusConflict || body["reason"] != "no_sweep_policy" {
		t.Fatalf("second removal: status=%d body=%v", status, body)
	}

	status, body = h.openNow(t)
	if status != http.StatusConflict || body["reason"] != "no_sweepable_assets" {
		t.Fatalf("open with no policy: status=%d body=%v", status, body)
	}
	if status, policy = h.do(t, http.MethodPost, assetPath, setBody); status != http.StatusOK {
		t.Fatalf("set again: status = %d, body=%v", status, policy)
	}
	status, body = h.openNow(t)
	if status != http.StatusOK || len(sessionIDs(t, body)) != 1 {
		t.Fatalf("open with the policy back: status=%d body=%v", status, body)
	}

	t.Run("refuses what the lane could not honour", func(t *testing.T) {
		for name, request := range map[string]string{
			"no threshold":        `{"sweep_enabled":true,"reason":"no threshold"}`,
			"finer than a sun":    `{"sweep_enabled":true,"minimum_sweep_amount":"0.0000001","reason":"dust"}`,
			"amounts to remove":   `{"sweep_enabled":false,"minimum_sweep_amount":"1","reason":"which is it"}`,
			"no verdict":          `{"reason":"no verdict"}`,
			"an empty reason":     `{"sweep_enabled":true,"minimum_sweep_amount":"1","reason":"  "}`,
			"a negative retainer": `{"sweep_enabled":true,"minimum_sweep_amount":"1","retain_amount":"-1","reason":"x"}`,
		} {
			status, body := h.do(t, http.MethodPost, assetPath, request)
			if status != http.StatusBadRequest {
				t.Fatalf("%s: status = %d, body=%v, want 400", name, status, body)
			}
		}
		status, body := h.do(t, http.MethodPost, assetPath,
			`{"sweep_enabled":true,"minimum_sweep_amount":"0.0000001","reason":"dust"}`)
		if message, _ := body["error"].(string); status != http.StatusBadRequest ||
			!strings.Contains(message, "precision") {
			t.Fatalf("an over-precise threshold: status=%d body=%v, want the precision refusal", status, body)
		}
		status, _ = h.do(t, http.MethodPost, "/api/v1/sweeps/assets/"+uuid.New().String(),
			`{"sweep_enabled":true,"minimum_sweep_amount":"1","reason":"nobody"}`)
		if status != http.StatusNotFound {
			t.Fatalf("unknown asset status = %d, want 404", status)
		}
	})

	t.Run("refuses a non-active asset", func(t *testing.T) {
		// Quarantine forces every capability off and takes the policy with it.
		testutil.MustExec(t, h.DB, `
			UPDATE chain_asset_states
			   SET state = 'quarantined', reason_code = 'operator_hold',
			       deposit_enabled = false, withdraw_enabled = false, sweep_enabled = false
			 WHERE chain_asset_id = ?`, h.NativeAsset)
		status, body := h.do(t, http.MethodPost, assetPath, setBody)
		if status != http.StatusConflict || body["reason"] != "asset_not_active" {
			t.Fatalf("status = %d, body=%v", status, body)
		}
		if !strings.Contains(body["message"].(string), "quarantined") {
			t.Fatalf("the refusal does not name the state: %v", body["message"])
		}

		// The database owns the invariant: bypassing the handler is refused by
		// ck_chain_asset_states_capabilities, SQLSTATE 23514, by name.
		err := h.DB.Exec(`
			UPDATE chain_asset_states SET sweep_enabled = true WHERE chain_asset_id = ?`,
			h.NativeAsset).Error
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23514" ||
			pgErr.ConstraintName != "ck_chain_asset_states_capabilities" {
			t.Fatalf("direct gate on a quarantined asset: err=%v, want 23514 ck_chain_asset_states_capabilities", err)
		}
	})
}
