package chains

import (
	"strings"
	"testing"

	"fiatless/internal/bitcoinoutbound"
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

// TestCoverageAcceptsTheExactSet, first, because a checker that rejects
// everything also passes every rejection test.
func TestCoverageAcceptsTheExactSet(t *testing.T) {
	expected := canonicalScannerTasks("bitcoin", "net-1")
	if err := validateCanonicalTaskCoverage(
		"Bitcoin", named(expected...), expected); err != nil {
		t.Fatalf("the exact set was rejected: %v", err)
	}
	// Order must not matter: Tasks() appends lanes in whatever order the chain
	// composes them.
	shuffled := []string{expected[2], expected[0], expected[1]}
	if err := validateCanonicalTaskCoverage(
		"Bitcoin", named(shuffled...), expected); err != nil {
		t.Fatalf("a reordered set was rejected: %v", err)
	}
}

// TestCoverageRejectsAMissingLoop is the silent-stall half. A lane short one
// loop starts cleanly and then simply does not do that part of its job.
func TestCoverageRejectsAMissingLoop(t *testing.T) {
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

// TestCoverageRejectsAnExtraTask is the double-count half: a legacy writer still
// scheduled beside the canonical scanner credits every deposit twice.
func TestCoverageRejectsAnExtraTask(t *testing.T) {
	expected := canonicalScannerTasks("bitcoin", "net-1")
	withLegacy := named(append(append([]string{}, expected...),
		"bitcoin-blocks-legacy")...)
	err := validateCanonicalTaskCoverage("Bitcoin", withLegacy, expected)
	if err == nil {
		t.Fatal("a legacy task scheduled beside the canonical scanner was accepted")
	}
}

// TestCoverageRejectsASubstitution is the case a count check alone would miss:
// the right NUMBER of tasks, one of them wrong.
func TestCoverageRejectsASubstitution(t *testing.T) {
	expected := canonicalScannerTasks("xrpl", "net-1")
	swapped := named(expected[0], expected[1], "canonical-xrpl-watchdog-net-2")
	err := validateCanonicalTaskCoverage("XRPL", swapped, expected)
	if err == nil {
		t.Fatal("a task for another network was accepted")
	}
	if !strings.Contains(err.Error(), "unexpected") {
		t.Fatalf("rejected with %q, which is the count rather than the identity", err)
	}
}

// TestCoverageRejectsADuplicate. Two registrations of one loop is a scheduler
// running it twice, which for a settlement loop means two attempts at the same
// money.
func TestCoverageRejectsADuplicate(t *testing.T) {
	expected := canonicalScannerTasks("tron", "net-1")
	doubled := named(expected[0], expected[0], expected[1])
	err := validateCanonicalTaskCoverage("Tron", doubled, expected)
	if err == nil {
		t.Fatal("a duplicated task was accepted")
	}
	if !strings.Contains(err.Error(), "duplicate") &&
		!strings.Contains(err.Error(), "unexpected") {
		t.Fatalf("rejected with %q", err)
	}
}

// TestEveryLaneNamesEveryLoopItSchedules guards the property the four
// validators rest on.
//
// TaskNames now MAPS OVER Tasks rather than restating it, so drift is structural
// rather than clerical — this test is what proves that refactor holds, and would
// catch a future TaskNames that went back to a hand-written list. It also pins
// the names themselves, which are what a running deployment's schedule is keyed
// on and cannot change silently.
func TestEveryLaneNamesEveryLoopItSchedules(t *testing.T) {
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

	// The names themselves, pinned. A deployment's schedule is keyed on these,
	// and the count checks above would happily accept a wholesale rename.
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

func expectLoops(t *testing.T, lane string, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("%s schedules %v, want %v", lane, got, want)
	}
}
