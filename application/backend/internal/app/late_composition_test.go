package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/app/chains"
)

// As a provider pool answers a burst: HTTP 200, each head read refused inside the batch, the first time only.
func refusingFirstHeads(next http.Handler) (http.Handler, *atomic.Int64) {
	var refused atomic.Int64
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		var batch []struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if json.Unmarshal(body, &batch) == nil && len(batch) > 0 && batch[0].Method == "eth_getBlockByNumber" &&
			refused.CompareAndSwap(0, 1) {
			answers := make([]map[string]any, 0, len(batch))
			for _, element := range batch {
				answers = append(answers, map[string]any{"jsonrpc": "2.0", "id": element.ID, "error": map[string]any{
					"code": -32005, "message": "unexpected http failure with status code 429"}})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(answers)
			return
		}
		next.ServeHTTP(w, r)
	}), &refused
}

// A node that refuses a start's first preflight and then answers costs no restart: the start composes the network
// on its second attempt, before any lane runs, and nothing is left to retry.
func TestAStartComposesANetworkWhoseNodeRefusedItsFirstPreflight(t *testing.T) {
	admin := composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
	fixture := newDynamicEVMFixture(t, admin, healthyEVMChainID, lateEVMChainID)
	handler, refused := refusingFirstHeads(evmTestHandler(t, lateEVMChainID, fixture.heads[lateEVMChainID]))
	node := httptest.NewServer(handler)
	t.Cleanup(node.Close)
	t.Setenv(fmt.Sprintf("APP_%d_RPC_URL", lateEVMChainID), node.URL+"/rpc-path-secret?key=query-secret")

	application := composeApp(t)
	if refused.Load() != 1 {
		t.Fatal("premise: the node refused no preflight")
	}
	requireComposed(t, application, "Bitcoin", evmChainName)
	if len(application.ChainFailures) != 0 {
		t.Fatalf("the start left out %v after its node answered the second attempt", application.ChainFailures)
	}
	if got := chains.EnabledBlockchainIDs([]chains.Chain{composedChain(t, application, evmChainName)}); len(got) != 2 {
		t.Fatalf("EVM runs %v, want both networks", got)
	}
	ctx, recompose := context.WithCancelCause(context.Background())
	application.RetryLeftOutChains(ctx, time.Millisecond, time.Millisecond, recompose)
	if cause := context.Cause(ctx); cause != nil {
		t.Fatalf("a start that composed everything asked for a restart: %v", cause)
	}
	requireScans(t, application, admin, fixture.heads[lateEVMChainID], evmNetworkID(lateEVMChainID))
}

// A late composition that keeps recurring restarts later each time: at once, then after the spacing, twice it, up to the
// ceiling; after a quiet spell, at once again. Each restart is in the audit trail.
func TestEachLaterRestartWaitsLongerUpToItsCeiling(t *testing.T) {
	admin := composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
	application := composeApp(t)
	spacing, ceiling, memory := restartSpacing, restartCeiling, restartMemory
	t.Cleanup(func() { restartSpacing, restartCeiling, restartMemory = spacing, ceiling, memory })
	restartSpacing, restartCeiling, restartMemory = 300*time.Millisecond, 700*time.Millisecond, time.Minute

	turn := func() time.Duration {
		t.Helper()
		started := time.Now()
		if !application.awaitRestartTurn(context.Background(), []string{"Bitcoin"}) {
			t.Fatal("the turn ended without a restart")
		}
		return time.Since(started)
	}
	// Each wait counts from the restart before it, so the gaps stand on their own.
	for index, want := range []time.Duration{0, 300 * time.Millisecond, 600 * time.Millisecond, 700 * time.Millisecond} {
		waited := turn()
		if waited < want-50*time.Millisecond || waited > want+250*time.Millisecond {
			t.Fatalf("restart %d waited %s, want about %s", index+1, waited, want)
		}
	}
	host, _ := os.Hostname()
	var restarts []int64
	if err := admin.Raw(`SELECT (after_state->>'restart')::bigint FROM audit_events
	                      WHERE action = ? AND actor_id = ? AND actor_type = 'system' ORDER BY occurred_at`,
		recomposeRestartAction, host).Scan(&restarts).Error; err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(restarts) != "[1 2 3 4]" {
		t.Fatalf("recorded restarts %v, want 1 to 4", restarts)
	}
	// A day of restarts at the ceiling still waits the ceiling: no doubling runs past it.
	execAdmin(t, admin, `INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, after_state,
	                     occurred_at) VALUES (gen_random_uuid(), 'system', ?, ?, 'process', ?, '{"restart": 70}', clock_timestamp())`,
		host, recomposeRestartAction, host)
	if waited := turn(); waited < 650*time.Millisecond || waited > 950*time.Millisecond {
		t.Fatalf("restart 71 waited %s, want about the 700ms ceiling", waited)
	}
	restartMemory = 100 * time.Millisecond
	time.Sleep(150 * time.Millisecond)
	if waited := turn(); waited > 200*time.Millisecond {
		t.Fatalf("a restart after a quiet spell waited %s, want none", waited)
	}

	// A stop during the wait restarts nothing.
	restartMemory = time.Minute
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if application.awaitRestartTurn(ctx, []string{"Bitcoin"}) {
		t.Fatal("a turn the process stopped during still restarted")
	}
}
