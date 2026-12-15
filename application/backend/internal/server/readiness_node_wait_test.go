package server

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/app"
	"github.com/devforth/fiatless/application/backend/internal/app/chains"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/routes"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A composed chain: the networks it runs, what it cannot credit and where it does not sweep.
type stubChain struct {
	networks []uuid.UUID
	gaps     []string
	skips    []string
}

func (stubChain) Name() string                       { return "Stub chain" }
func (stubChain) Config() any                        { return nil }
func (stubChain) ApplyProcessMode(config.Mode) error { return nil }
func (c stubChain) BlockchainIDs() []uuid.UUID       { return c.networks }
func (stubChain) Init(chains.Deps) (bool, error)     { return true, nil }
func (c stubChain) CoverageGaps() []string           { return c.gaps }
func (c stubChain) SkippedSweeps() []string          { return c.skips }

func TestReadinessNamesWhatANodeCannotServe(t *testing.T) {
	// Spelled out: the runbook and an operator's alert rules match these names.
	for _, reason := range []string{
		"evm_node_response_too_large",
		"evm_node_state_unavailable", "evm_node_no_trace_method", "evm_node_trace_refused", "evm_node_slower_than_run",
		"evm_node_history_unavailable", "evm_node_trace_failed", "bitcoin_node_response_too_large",
		"bitcoin_node_block_unproven", "solana_node_history_unavailable",
		"solana_node_response_too_large", "solana_node_answer_malformed", "solana_node_slower_than_lease",
		"solana_node_height_discontinuous", "tron_node_response_too_large", "tron_node_logs_too_many",
		"tron_node_logs_unmatched", "tron_node_slower_than_lease", "xrpl_node_response_too_large",
	} {
		t.Run("a scanner waiting as "+reason+" is named without withholding traffic", func(t *testing.T) {
			ownerDB := testutil.NewPostgresDB(t)
			blockchainID := seedHaltedCheckpoint(t, ownerDB)
			mustSeed(t, ownerDB, `
				UPDATE chain_sync_checkpoints
				   SET halted_at = NULL, halt_reason = NULL, last_error = ?
				 WHERE blockchain_id = ?`, reason, blockchainID)
			router, _ := readinessFixture(t, openRuntimeDatabase(t, ownerDB), blockchainID)

			report, code := getReadiness(t, router)
			if code != http.StatusOK || report.Status != readinessReady {
				t.Fatalf("one chain waiting on its node took the API out of rotation: %d %+v", code, report)
			}
			detail := checkDetail(report, "money_lanes")
			runbook, other := "https://devforth.github.io/fiatless/operate/connect/evm-nodes#waiting-on-the-node", "https://devforth.github.io/fiatless/operate/alerts/scanners#scannerbehindhead"
			if !strings.HasPrefix(reason, "evm_") {
				runbook, other = other, runbook
			}
			if !strings.Contains(detail, "metrics scrape test ("+reason+")") ||
				!strings.Contains(detail, runbook) || strings.Contains(detail, other) {
				t.Fatalf("money_lanes did not name the waiting chain, its reason and its runbook alone: %q", detail)
			}
			// The run's budget and the latency its node must keep, beside a slow node alone.
			budget := "evm_node_slower_than_run: no block finished inside the live scanner's 8s run, so its node " +
				"must answer a block, its receipts and its trace together well inside that, on BSC each well under " +
				"700ms (https://devforth.github.io/fiatless/operate/install/launch-checklist#nodes)"
			if strings.Contains(detail, budget) != (reason == "evm_node_slower_than_run") {
				t.Fatalf("money_lanes named the run's budget %t for %s: %q", strings.Contains(detail, budget), reason,
					detail)
			}
		})
	}

	t.Run("a network that credits less is named on the chains check", func(t *testing.T) {
		runtimeDB := openRuntimeDatabase(t, testutil.NewPostgresDB(t))
		_, scheduler := readinessFixture(t, runtimeDB)
		const gap = "network eip155:97 answers neither debug_traceBlockByNumber nor trace_block"
		a := &app.App{
			Repositories: repositories.NewRepositories(runtimeDB), Scheduler: scheduler,
			Chains: []chains.Chain{stubChain{gaps: []string{gap}}},
		}
		router := routes.NewRouter()
		registerHealthRoutes(router, newReadinessProbe(a), readsDetails)

		report, code := getReadiness(t, router)
		if code != http.StatusOK || report.Status != readinessReady {
			t.Fatalf("a coverage gap took the API out of rotation: %d %+v", code, report)
		}
		if detail := checkDetail(report, "chains"); !strings.Contains(detail, gap) {
			t.Fatalf("chains check did not name the gap: %q", detail)
		}

		a.ChainFailures = []app.ChainFailure{{Chain: "EVM", Err: errors.New("network eip155:56 left out")}}
		router = routes.NewRouter()
		registerHealthRoutes(router, newReadinessProbe(a), readsDetails)
		report, _ = getReadiness(t, router)
		if detail := checkDetail(report, "chains"); report.Status != readinessDegraded ||
			!strings.Contains(detail, "left out") || !strings.Contains(detail, gap) {
			t.Fatalf("a failure beside a gap = %q %q, want degraded naming both", report.Status, detail)
		}
	})

	t.Run("a network whose sweep lane was skipped is named on money_lanes", func(t *testing.T) {
		runtimeDB := openRuntimeDatabase(t, testutil.NewPostgresDB(t))
		_, scheduler := readinessFixture(t, runtimeDB)
		const skip = `network eip155:1: asset "evm:erc20:0xdac17f958d2ee523a2206206994597c13d831ec7" ` +
			`(chain asset 1d1e9e7c-0b5c-5d6c-8a52-9c1f3c3c1a11) on EVM carries the sweep capability but has no sweep policy`
		a := &app.App{
			Repositories: repositories.NewRepositories(runtimeDB), Scheduler: scheduler,
			Chains: []chains.Chain{stubChain{skips: []string{skip}}},
		}
		router := routes.NewRouter()
		registerHealthRoutes(router, newReadinessProbe(a), readsDetails)

		report, code := getReadiness(t, router)
		if code != http.StatusOK || report.Status != readinessReady {
			t.Fatalf("a skipped sweep lane took the API out of rotation: %d %+v", code, report)
		}
		if detail := checkDetail(report, "money_lanes"); !strings.Contains(detail,
			"sweeping nothing on these networks until you fix each and recreate the api: "+skip) {
			t.Fatalf("money_lanes did not name the skipped network and why: %q", detail)
		}
	})
}
