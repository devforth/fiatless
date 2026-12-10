package server

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/app"
	"github.com/devforth/fiatless/application/backend/internal/app/chains"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/routes"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A composed chain with one network halted by a treasury its seed does not derive.
type haltedStubChain struct {
	stubChain
	halts []provisioning.TreasuryHalt
}

func (c haltedStubChain) TreasuryHalts() []provisioning.TreasuryHalt { return c.halts }

// A halt holds one network's money work, not the API: /readyz stays ready and names the network and both treasuries.
func TestReadinessNamesAHaltedTreasuryWithoutWithholdingTraffic(t *testing.T) {
	runtimeDB := openRuntimeDatabase(t, testutil.NewPostgresDB(t))
	_, scheduler := readinessFixture(t, runtimeDB)
	halted := haltedStubChain{halts: []provisioning.TreasuryHalt{{
		BlockchainID: uuid.New(), Network: "tron:0xcd8690dc",
		Bound: "TLa2f6VPqDgRE67v1736s7bJ8Ray5wYjU7", Derived: "T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb",
		Reason: errors.New("the drift, field by field"),
	}}}
	a := &app.App{
		Repositories: repositories.NewRepositories(runtimeDB), Scheduler: scheduler,
		Chains: []chains.Chain{halted, stubChain{}},
	}
	router := routes.NewRouter()
	registerHealthRoutes(router, newReadinessProbe(a), readsDetails)

	report, code := getReadiness(t, router)
	if code != http.StatusOK || report.Status != readinessReady {
		t.Fatalf("a halted network took the API out of rotation: %d %+v", code, report)
	}
	detail := checkDetail(report, "money_lanes")
	for _, want := range []string{
		"halted by a treasury binding this seed does not derive",
		"network tron:0xcd8690dc is bound to treasury TLa2f6VPqDgRE67v1736s7bJ8Ray5wYjU7, and this seed derives " +
			"T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb",
		"https://devforth.github.io/fiatless/operate/security/custody#a-start-on-another-seed-halts-the-network",
	} {
		if !strings.HasPrefix(detail, "ok: ") || !strings.Contains(detail, want) {
			t.Fatalf("money_lanes %q does not say %q", detail, want)
		}
	}
	if strings.Contains(detail, "field by field") {
		t.Fatalf("money_lanes repeats the halt's reason, which belongs in the log: %q", detail)
	}
}
