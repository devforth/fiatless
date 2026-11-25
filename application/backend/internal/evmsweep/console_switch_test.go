package evmsweep_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/routes"
	"fiatless/internal/routes/sweeps"

	"github.com/google/uuid"
)

func (h *consoleSweepHarness) switchTo(t *testing.T, body string) (int, map[string]any) {
	t.Helper()
	return h.do(t, http.MethodPost, "/api/v1/sweeps/networks/"+h.NetworkID.String(), body)
}

func (h *consoleSweepHarness) sweepState(t *testing.T) map[string]any {
	t.Helper()
	status, body := h.do(t, http.MethodGet, "/api/v1/sweeps/assets?network_id="+h.NetworkID.String(), "")
	if status != http.StatusOK {
		t.Fatalf("read the network's sweeping: %d %v", status, body)
	}
	return body
}

// Off stops the tick, never a person's Sweep now; on names what still needs a minimum. One audit row each.
func TestConsoleTurnsAutoSweepOffAndOnAndSweepNowStillOpens(t *testing.T) {
	t.Parallel()
	h := newConsoleSweepHarness(t, true)
	ctx := context.Background()

	status, off := h.switchTo(t, `{"enabled":false,"reason":"fee spike"}`)
	if status != http.StatusOK || off["auto_sweep"] != false || off["audit_event_id"] == nil ||
		len(off["needs_minimum"].([]any)) != 0 {
		t.Fatalf("turn off: %d %v", status, off)
	}
	if state := h.sweepState(t); state["auto_sweep"] != false || state["lane_enabled"] != true ||
		state["opens_now"] != true {
		t.Fatalf("the network page reads %v after off", state)
	}
	if err := h.Worker.QueueSessions(ctx); err != nil {
		t.Fatalf("a tick while off: %v", err)
	}
	if got := h.sessionCount(t); got != 0 {
		t.Fatalf("the tick opened %d sessions on a network turned off", got)
	}
	status, opened := h.openNow(t)
	if status != http.StatusOK || len(sessionIDs(t, opened)) != 1 {
		t.Fatalf("Sweep now while off: %d %v, want one session", status, opened)
	}

	// The fixture's coin has no default: the native waits for a person's minimum.
	status, on := h.switchTo(t, `{"enabled":true,"reason":"fees are back"}`)
	needs, _ := on["needs_minimum"].([]any)
	if status != http.StatusOK || on["auto_sweep"] != true || len(needs) != 1 || needs[0] != h.NativeAsset.String() {
		t.Fatalf("turn on: %d %v, want the native named as needing a minimum", status, on)
	}
	if state := h.sweepState(t); state["auto_sweep"] != true {
		t.Fatalf("the network page reads %v after on", state)
	}
	var audited int64
	if err := h.DB.Raw(`
		SELECT count(*) FROM audit_events
		 WHERE action = 'blockchain.sweep_switch' AND target_id = ? AND actor_id = 'operator:console'`,
		h.NetworkID.String()).Scan(&audited).Error; err != nil || audited != 2 {
		t.Fatalf("%d switch audit rows (%v), want one per write", audited, err)
	}

	for name, request := range map[string]string{
		"no verdict":         `{"reason":"which way"}`,
		"an empty reason":    `{"enabled":false,"reason":" "}`,
		"a bidi control":     `{"enabled":false,"reason":"pay ‮out"}`,
		"an unknown member":  `{"enabled":false,"reason":"x","network_id":"y"}`,
		"a reason past 200":  `{"enabled":false,"reason":"` + strings.Repeat("r", 201) + `"}`,
		"not a JSON boolean": `{"enabled":"false","reason":"x"}`,
	} {
		if status, body := h.switchTo(t, request); status != http.StatusBadRequest {
			t.Fatalf("%s: %d %v, want 400", name, status, body)
		}
	}
	if status, _ := h.do(t, http.MethodPost, "/api/v1/sweeps/networks/"+uuid.New().String(),
		`{"enabled":false,"reason":"nobody"}`); status != http.StatusNotFound {
		t.Fatalf("an unknown network: %d, want 404", status)
	}
	if status, _ := h.do(t, http.MethodPost, "/api/v1/sweeps/networks/not-a-uuid",
		`{"enabled":false,"reason":"x"}`); status != http.StatusBadRequest {
		t.Fatalf("a malformed network id: %d, want 400", status)
	}
	if err := h.DB.Raw(`SELECT count(*) FROM audit_events WHERE action = 'blockchain.sweep_switch'`).
		Scan(&audited).Error; err != nil || audited != 2 {
		t.Fatalf("a refused switch wrote an audit row: %d (%v)", audited, err)
	}
}

const longReason = "rrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrr" +
	"rrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrr"

// What the network page shows: who chose each minimum, what a person stopped, when money last moved.
func TestTheNetworkPageReadsEachPolicysSourceTheDeclinesAndTheLastSweep(t *testing.T) {
	t.Parallel()
	settled := evmsweep.NewSettledSweepFixture(t)
	router := routes.NewRouter()
	sweeps.NewHandler(settled.DB, nil, nil).Register(router)
	h := &consoleSweepHarness{ConsoleSweepFixture: &evmsweep.ConsoleSweepFixture{
		DB: settled.DB, NetworkID: settled.NetworkID}, router: router}

	state := h.sweepState(t)
	last, err := time.Parse(time.RFC3339Nano, state["last_sweep_at"].(string))
	if err != nil || !last.Equal(settled.SettledAt) {
		t.Fatalf("last sweep %v (%v), want the settled item's %v", state["last_sweep_at"], err, settled.SettledAt)
	}
	if state["lane_enabled"] != false || state["opens_now"] != false || state["auto_sweep"] != true {
		t.Fatalf("a network with no lane here: %v", state)
	}
	token := func(state map[string]any) map[string]any {
		for _, entry := range state["assets"].([]any) {
			if asset := entry.(map[string]any); asset["id"] == settled.TokenAsset.String() {
				return asset
			}
		}
		t.Fatalf("the token is not listed: %v", state)
		return nil
	}
	for _, entry := range state["assets"].([]any) {
		if asset := entry.(map[string]any); asset["source"] != "default" || asset["declined"] != false {
			t.Fatalf("a default policy reads %v", asset)
		}
	}

	tokenPath := "/api/v1/sweeps/assets/" + settled.TokenAsset.String()
	if status, body := h.do(t, http.MethodPost, tokenPath,
		`{"sweep_enabled":true,"minimum_sweep_amount":"5","reason":"above 5"}`); status != http.StatusOK {
		t.Fatalf("set the token's minimum: %d %v", status, body)
	}
	if asset := token(h.sweepState(t)); asset["source"] != "set" || asset["minimum_sweep_amount"] != "5" {
		t.Fatalf("a person's policy reads %v", asset)
	}
	if status, body := h.do(t, http.MethodPost, tokenPath, `{"sweep_enabled":false,"reason":"stop it"}`); status !=
		http.StatusOK {
		t.Fatalf("remove the token's policy: %d %v", status, body)
	}
	if asset := token(h.sweepState(t)); asset["declined"] != true || asset["source"] != nil ||
		asset["minimum_sweep_amount"] != nil {
		t.Fatalf("a removed policy reads %v", asset)
	}
}

// Bitcoin keeps its minimum in BITCOIN_SWEEP_MINIMUM_SAT: the lane's own figure shows where a policy would.
func TestALaneKeepingItsOwnMinimumShowsItAsTheNativesDefault(t *testing.T) {
	t.Parallel()
	fixture := evmsweep.NewConsoleSweepFixture(t)
	router := routes.NewRouter()
	sweeps.NewHandler(fixture.DB, nil, map[uuid.UUID]string{fixture.NetworkID: "0.001"}).Register(router)
	h := &consoleSweepHarness{ConsoleSweepFixture: fixture, router: router}
	for _, entry := range h.sweepState(t)["assets"].([]any) {
		if asset := entry.(map[string]any); asset["standard"] == "native" && (asset["minimum_sweep_amount"] != "0.001" ||
			asset["retain_amount"] != "0" || asset["source"] != "default") {
			t.Fatalf("the native reads %v, want the lane's own minimum", asset)
		}
	}
}
