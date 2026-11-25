package chains

import (
	"strings"
	"testing"
	"time"

	"fiatless/internal/bitcoinoutbound"
	"fiatless/internal/evmoutbound"
	"fiatless/internal/evmsweep"
	"fiatless/internal/solanaoutbound"
	"fiatless/internal/tasks"
	"fiatless/internal/tronoutbound"
	"fiatless/internal/xrploutbound"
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
	shuffled := []string{expected[3], expected[2], expected[0], expected[1]}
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
	swapped := named(expected[0], expected[1], expected[3], "canonical-xrpl-watchdog-net-2")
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
	doubled := named(expected[0], expected[0], expected[1], expected[2])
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
	sweepSettings := bitcoinoutbound.SweepSettings{Enabled: true}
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
}

// No lane reads a poll setting: each paces itself from its own constant.
func TestEveryLanePollsWithoutASetting(t *testing.T) {
	t.Parallel()
	bitcoin := &bitcoinoutbound.Worker{}
	evm := &evmChain{withdrawalWorker: &evmoutbound.Worker{}}
	for name, scheduled := range map[string][]tasks.Task{
		"evm withdrawal":     evm.withdrawalTasks(),
		"evm sweep":          (&evmsweep.SweepWorker{}).Tasks(evm.sweepTaskConfig()),
		"bitcoin withdrawal": bitcoin.Tasks(bitcoinoutbound.TaskConfig{}),
		"bitcoin sweep": bitcoin.SweepTasks(bitcoinoutbound.SweepNetwork{},
			bitcoinoutbound.SweepSettings{Enabled: true}),
		"tron withdrawal":   (&tronoutbound.Worker{}).Tasks(tronoutbound.TaskConfig{}),
		"tron sweep":        (&evmsweep.TronSweepWorker{}).Tasks(evmsweep.TronSweepTaskConfig{}),
		"solana withdrawal": (&solanaoutbound.Worker{}).Tasks(solanaoutbound.TaskConfig{}),
		"solana sweep":      (&evmsweep.SolanaSweepWorker{}).Tasks(evmsweep.SolanaSweepTaskConfig{}),
		"xrpl withdrawal":   (&xrploutbound.Worker{}).Tasks(xrploutbound.TaskConfig{}),
		"xrpl sweep":        (&evmsweep.XRPLSweepWorker{}).Tasks(evmsweep.XRPLSweepTaskConfig{}),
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
