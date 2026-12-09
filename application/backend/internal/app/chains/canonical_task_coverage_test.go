package chains

import (
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/bitcoinoutbound"
	"github.com/devforth/fiatless/application/backend/internal/evmoutbound"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/solanaoutbound"
	"github.com/devforth/fiatless/application/backend/internal/sweeps"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/tronoutbound"
	"github.com/devforth/fiatless/application/backend/internal/xrploutbound"
)

func named(names ...string) []tasks.Task {
	out := make([]tasks.Task, 0, len(names))
	for _, name := range names {
		out = append(out, tasks.Task{Name: name})
	}
	return out
}

// Anti-vacuity: a checker that rejects everything passes every rejection test.
func TestCoverageAcceptsTheExactSet(t *testing.T) {
	t.Parallel()
	expected := canonicalScannerTasks("bitcoin", "net-1")
	if err := validateCanonicalTaskCoverage(
		"Bitcoin", named(expected...), expected); err != nil {
		t.Fatalf("the exact set was rejected: %v", err)
	}
	shuffled := []string{expected[3], expected[2], expected[0], expected[4], expected[1]}
	if err := validateCanonicalTaskCoverage(
		"Bitcoin", named(shuffled...), expected); err != nil {
		t.Fatalf("a reordered set was rejected: %v", err)
	}
}

func TestCoverageRejectsAMissingLoop(t *testing.T) {
	t.Parallel()
	expected := append(canonicalScannerTasks("solana", "net-1"),
		(&solanaoutbound.Worker{}).TaskNames(solanaoutbound.TaskConfig{})...)
	short := named(expected[:len(expected)-1]...)
	err := validateCanonicalTaskCoverage("Solana", short, expected)
	if err == nil {
		t.Fatal("a schedule missing its settlement loop was accepted")
	}
	if !strings.Contains(err.Error(), "coverage") {
		t.Fatalf("rejected with %q, which is not the coverage count", err)
	}
}

func TestCoverageRejectsAnExtraTask(t *testing.T) {
	t.Parallel()
	expected := canonicalScannerTasks("bitcoin", "net-1")
	withExtra := named(append(append([]string{}, expected...),
		"bitcoin-blocks-extra")...)
	err := validateCanonicalTaskCoverage("Bitcoin", withExtra, expected)
	if err == nil {
		t.Fatal("a task scheduled beside the canonical scanner was accepted")
	}
}

func TestCoverageRejectsASubstitution(t *testing.T) {
	t.Parallel()
	expected := canonicalScannerTasks("xrpl", "net-1")
	swapped := named(expected[0], expected[1], expected[3], expected[4], "canonical-xrpl-watchdog-net-2")
	err := validateCanonicalTaskCoverage("XRPL", swapped, expected)
	if err == nil {
		t.Fatal("a task for another network was accepted")
	}
	if !strings.Contains(err.Error(), "unexpected") {
		t.Fatalf("rejected with %q, which is the count rather than the identity", err)
	}
}

func TestCoverageRejectsADuplicate(t *testing.T) {
	t.Parallel()
	expected := canonicalScannerTasks("tron", "net-1")
	doubled := named(expected[0], expected[0], expected[1], expected[2], expected[4])
	err := validateCanonicalTaskCoverage("Tron", doubled, expected)
	if err == nil {
		t.Fatal("a duplicated task was accepted")
	}
	if !strings.Contains(err.Error(), "duplicate") &&
		!strings.Contains(err.Error(), "unexpected") {
		t.Fatalf("rejected with %q", err)
	}
}

func TestEveryLaneNamesEveryLoopItSchedules(t *testing.T) {
	t.Parallel()
	bitcoinWorker := &bitcoinoutbound.Worker{}
	sweepSettings := bitcoinoutbound.SweepSettings{}
	for name, lane := range map[string]struct {
		scheduled []tasks.Task
		named     []string
	}{
		"bitcoin withdrawal": {
			bitcoinWorker.Tasks(bitcoinoutbound.TaskConfig{}),
			bitcoinWorker.TaskNames(bitcoinoutbound.TaskConfig{})},
		"bitcoin sweep": {
			bitcoinWorker.SweepTasks(bitcoinoutbound.SweepNetwork{}, sweepSettings),
			bitcoinWorker.SweepTaskNames(bitcoinoutbound.SweepNetwork{}, sweepSettings)},
		"xrpl withdrawal": {
			(&xrploutbound.Worker{}).Tasks(xrploutbound.TaskConfig{}),
			(&xrploutbound.Worker{}).TaskNames(xrploutbound.TaskConfig{})},
		"solana withdrawal": {
			(&solanaoutbound.Worker{}).Tasks(solanaoutbound.TaskConfig{}),
			(&solanaoutbound.Worker{}).TaskNames(solanaoutbound.TaskConfig{})},
		"tron withdrawal": {
			(&tronoutbound.Worker{}).Tasks(tronoutbound.TaskConfig{}),
			(&tronoutbound.Worker{}).TaskNames(tronoutbound.TaskConfig{})},
	} {
		if len(lane.scheduled) != len(lane.named) {
			t.Fatalf("%s schedules %d tasks but names %d",
				name, len(lane.scheduled), len(lane.named))
		}
		if err := validateCanonicalTaskCoverage(name, lane.scheduled, lane.named); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, task := range lane.scheduled {
			if task.Do == nil {
				t.Fatalf("%s task %q has no work function", name, task.Name)
			}
		}
	}

	// Pinned: a deployment's schedule is keyed on these names.
	expectLoops(t, "bitcoin withdrawal",
		bitcoinWorker.TaskNames(bitcoinoutbound.TaskConfig{}),
		"canonical-bitcoin-withdrawal-broadcast",
		"canonical-bitcoin-withdrawal-settlement")
	expectLoops(t, "bitcoin sweep",
		bitcoinWorker.SweepTaskNames(bitcoinoutbound.SweepNetwork{}, sweepSettings),
		"canonical-bitcoin-sweep-open", "canonical-bitcoin-sweep-execute",
		"canonical-bitcoin-sweep-link", "canonical-bitcoin-sweep-settlement")
	expectLoops(t, "xrpl withdrawal",
		(&xrploutbound.Worker{}).TaskNames(xrploutbound.TaskConfig{}),
		"canonical-xrpl-withdrawal-broadcast",
		"canonical-xrpl-withdrawal-recovery",
		"canonical-xrpl-withdrawal-settlement")
	expectLoops(t, "solana withdrawal",
		(&solanaoutbound.Worker{}).TaskNames(solanaoutbound.TaskConfig{}),
		"canonical-solana-withdrawal-broadcast",
		"canonical-solana-withdrawal-recovery",
		"canonical-solana-withdrawal-settlement")
	expectLoops(t, "tron withdrawal",
		(&tronoutbound.Worker{}).TaskNames(tronoutbound.TaskConfig{}),
		"canonical-tron-withdrawal-broadcast",
		"canonical-tron-withdrawal-recovery",
		"canonical-tron-withdrawal-settlement")
	// Each account family's sweeps run on its payout lane's sweep instance, beside the planner that queues them.
	lanes := composedSweeps()
	expectLoops(t, "evm sweep", outbound.TaskNames(lanes.evm.sweepTasks()),
		"canonical-evm-sweep-withdrawal-broadcast", "canonical-evm-sweep-withdrawal-settlement",
		"canonical-evm-sweep-withdrawal-recovery", "canonical-evm-sweep-withdrawal-reconciliation",
		"canonical-evm-sweep-planner")
	expectLoops(t, "tron sweep", outbound.TaskNames(lanes.tron.sweepTasks()),
		"canonical-tron-sweep-withdrawal-broadcast", "canonical-tron-sweep-withdrawal-recovery",
		"canonical-tron-sweep-withdrawal-settlement", "canonical-tron-sweep-planner")
	expectLoops(t, "solana sweep", outbound.TaskNames(lanes.solana.sweepTasks()),
		"canonical-solana-sweep-withdrawal-broadcast", "canonical-solana-sweep-withdrawal-recovery",
		"canonical-solana-sweep-withdrawal-settlement", "canonical-solana-sweep-planner")
	expectLoops(t, "xrpl sweep", outbound.TaskNames(lanes.xrpl.sweepTasks()),
		"canonical-xrpl-sweep-withdrawal-broadcast", "canonical-xrpl-sweep-withdrawal-recovery",
		"canonical-xrpl-sweep-withdrawal-settlement", "canonical-xrpl-sweep-planner")
}

type sweepLanes struct {
	evm    *evmChain
	tron   *tronChain
	solana *solanaChain
	xrpl   *xrplChain
}

// Each family as Provision leaves it with its sweep instance and planner composed.
func composedSweeps() sweepLanes {
	planner := &sweeps.Planner{}
	return sweepLanes{
		evm:    &evmChain{sweepWorker: &evmoutbound.Worker{}, sweepPlanner: planner},
		tron:   &tronChain{sweepWorker: &tronoutbound.SweepWorker{}, sweepPlanner: planner},
		solana: &solanaChain{sweepWorker: &solanaoutbound.SweepWorker{}, sweepPlanner: planner},
		xrpl:   &xrplChain{sweepWorker: &xrploutbound.SweepWorker{}, sweepPlanner: planner},
	}
}

// No lane reads a poll setting: each paces itself from its own constant.
func TestEveryLanePollsWithoutASetting(t *testing.T) {
	t.Parallel()
	bitcoin := &bitcoinoutbound.Worker{}
	for name, scheduled := range map[string][]tasks.Task{
		"evm withdrawal":     evmWithdrawalTasks("", &evmoutbound.Worker{}, 0),
		"evm sweep":          composedSweeps().evm.sweepTasks(),
		"bitcoin withdrawal": bitcoin.Tasks(bitcoinoutbound.TaskConfig{}),
		"bitcoin sweep": bitcoin.SweepTasks(bitcoinoutbound.SweepNetwork{},
			bitcoinoutbound.SweepSettings{}),
		"tron withdrawal":   (&tronoutbound.Worker{}).Tasks(tronoutbound.TaskConfig{}),
		"tron sweep":        composedSweeps().tron.sweepTasks(),
		"solana withdrawal": (&solanaoutbound.Worker{}).Tasks(solanaoutbound.TaskConfig{}),
		"solana sweep":      composedSweeps().solana.sweepTasks(),
		"xrpl withdrawal":   (&xrploutbound.Worker{}).Tasks(xrploutbound.TaskConfig{}),
		"xrpl sweep":        composedSweeps().xrpl.sweepTasks(),
	} {
		if len(scheduled) == 0 {
			t.Fatalf("%s scheduled nothing", name)
		}
		for _, task := range scheduled {
			if task.CycleDelay == nil || *task.CycleDelay <= 0 {
				t.Fatalf("%s: %q never waits between runs", name, task.Name)
			}
			// A signed Solana or XRPL transaction lands within about a minute, so its send ticks well inside it.
			sends := strings.HasSuffix(task.Name, "-broadcast") || strings.HasSuffix(task.Name, "-reserve")
			if sends && (strings.HasPrefix(name, "solana") || strings.HasPrefix(name, "xrpl")) &&
				*task.CycleDelay > 20*time.Second {
				t.Fatalf("%s: %q ticks every %s, past a third of its transaction's minute", name, task.Name,
					*task.CycleDelay)
			}
		}
	}
}

func expectLoops(t *testing.T, lane string, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("%s schedules %v, want %v", lane, got, want)
	}
}
