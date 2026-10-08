package server

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"fiatless/internal/app"
	"fiatless/internal/app/chains"
	"fiatless/internal/config"
	"fiatless/internal/repositories"
	"fiatless/internal/routes"
	"fiatless/internal/testutil"
)

type gapChain struct{ gaps []string }

func (gapChain) Name() string                       { return "Gap chain" }
func (gapChain) Config() any                        { return nil }
func (gapChain) ApplyProcessMode(config.Mode) error { return nil }
func (gapChain) BlockchainIDs() []uuid.UUID         { return nil }
func (gapChain) Init(chains.Deps) (bool, error)     { return true, nil }
func (c gapChain) CoverageGaps() []string           { return c.gaps }

func TestReadinessNamesWhatANodeCannotServe(t *testing.T) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	defer cleanup()

	// Spelled out: the runbook and an operator's alert rules match these names.
	for _, reason := range []string{"evm_node_state_unavailable", "evm_node_no_trace_method", "evm_node_trace_refused"} {
		t.Run("a scanner waiting as "+reason+" is named without withholding traffic", func(t *testing.T) {
			ownerDB := testutil.NewPostgresDB(t)
			blockchainID := seedHaltedCheckpoint(t, ownerDB)
			mustSeed(t, ownerDB, `
				UPDATE chain_sync_checkpoints
				   SET halted_at = NULL, halt_reason = NULL, last_error = ?
				 WHERE blockchain_id = ?`, reason, blockchainID)
			router, _ := readinessFixture(t, openRuntimeDatabase(t, ownerDB))

			report, code := getReadiness(t, router)
			if code != http.StatusOK || report.Status != readinessReady {
				t.Fatalf("one chain waiting on its node took the API out of rotation: %d %+v", code, report)
			}
			detail := checkDetail(report, "money_lanes")
			if !strings.Contains(detail, "metrics scrape test ("+reason+")") ||
				!strings.Contains(detail, "canonical-evm-runtime-provisioning.md") {
				t.Fatalf("money_lanes did not name the waiting chain, its reason and runbook: %q", detail)
			}
		})
	}

	t.Run("a network that credits less is named on the chains check", func(t *testing.T) {
		runtimeDB := openRuntimeDatabase(t, testutil.NewPostgresDB(t))
		_, scheduler := readinessFixture(t, runtimeDB)
		const gap = "network eip155:97 answers neither debug_traceBlockByNumber nor trace_block"
		a := &app.App{
			Repositories: repositories.NewRepositories(runtimeDB), Scheduler: scheduler,
			Chains: []chains.Chain{gapChain{gaps: []string{gap}}},
		}
		router := routes.NewRouter()
		registerHealthRoutes(router, newReadinessProbe(a))

		report, code := getReadiness(t, router)
		if code != http.StatusOK || report.Status != readinessReady {
			t.Fatalf("a coverage gap took the API out of rotation: %d %+v", code, report)
		}
		if detail := checkDetail(report, "chains"); !strings.Contains(detail, gap) {
			t.Fatalf("chains check did not name the gap: %q", detail)
		}

		a.ChainFailures = []app.ChainFailure{{Chain: "EVM", Err: errors.New("network eip155:56 left out")}}
		router = routes.NewRouter()
		registerHealthRoutes(router, newReadinessProbe(a))
		report, _ = getReadiness(t, router)
		if detail := checkDetail(report, "chains"); report.Status != readinessDegraded ||
			!strings.Contains(detail, "left out") || !strings.Contains(detail, gap) {
			t.Fatalf("a failure beside a gap = %q %q, want degraded naming both", report.Status, detail)
		}
	})
}
