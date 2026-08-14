package chains

import (
	"fmt"

	"fiatless/internal/tasks"
)

// validateCanonicalTaskCoverage proves that canonical mode owns a chain's
// schedule EXACTLY — no unexpected task beside it, and no canonical loop
// missing.
//
// # What each half of "exactly" is for
//
// An EXTRA task is the double-count hazard. A second writer for one network
// credits every deposit twice, which is what the deleted legacy block parsers
// did when they ran alongside the canonical scanner. Nothing in the tree emits
// one today; this keeps that from being a belief about the code as it happens
// to be written, and turns a reintroduced second writer into a startup failure.
//
// A MISSING task is the silent-stall hazard, and it is the one that motivated
// pulling this out of tron.go. That check listed the withdrawal lane's broadcast
// and recovery loops but not its settlement loop, which had been added
// meanwhile — so an enabled Tron lane aborted startup on a count mismatch. The
// same restatement in three more chains would have been three more of those.
// Every caller here passes names read from the lane itself.
func validateCanonicalTaskCoverage(
	chain string, provided []tasks.Task, expected []string,
) error {
	wanted := make(map[string]struct{}, len(expected))
	for _, name := range expected {
		if name == "" {
			return fmt.Errorf("canonical %s task coverage lists an empty name", chain)
		}
		if _, duplicate := wanted[name]; duplicate {
			return fmt.Errorf("canonical %s task %q is expected twice", chain, name)
		}
		wanted[name] = struct{}{}
	}
	if len(provided) != len(wanted) {
		return fmt.Errorf("canonical %s task coverage = %d, want %d",
			chain, len(provided), len(wanted))
	}
	seen := make(map[string]struct{}, len(provided))
	for _, task := range provided {
		if _, ok := wanted[task.Name]; !ok {
			return fmt.Errorf("unexpected canonical %s task %q", chain, task.Name)
		}
		if _, duplicate := seen[task.Name]; duplicate {
			return fmt.Errorf("duplicate canonical %s task %q", chain, task.Name)
		}
		seen[task.Name] = struct{}{}
	}
	return nil
}

// canonicalScannerTasks are the loops every canonical runtime schedules per
// network — the slice below is the list. Stated once here because the chains
// name them identically apart from the chain segment.
//
// No count, because there were two and they disagreed. "all four chains" meant
// the four callers of this helper; five chains name these loops, evmChain
// spelling them inline in its own ValidateTaskSet. A reader checking whether
// their chain was covered got the wrong answer from whichever number they
// happened to read.
func canonicalScannerTasks(chain, networkID string) []string {
	return []string{
		"canonical-" + chain + "-live-" + networkID,
		"canonical-" + chain + "-confirmation-" + networkID,
		"canonical-" + chain + "-watchdog-" + networkID,
	}
}

// The scheduler discovers a validator by type assertion, so a method that does
// not satisfy the interface is not a compile error — it is a chain whose task
// coverage silently stops being checked. These assertions turn that into one.
var (
	_ TaskSetValidator = (*bitcoinChain)(nil)
	_ TaskSetValidator = (*solanaChain)(nil)
	_ TaskSetValidator = (*xrplChain)(nil)
	_ TaskSetValidator = (*tronChain)(nil)
	_ TaskSetValidator = (*evmChain)(nil)
)

// requireCanonical refuses a chain that is not running canonical ingestion.
//
// There is no longer a second ingestion path to fall back to. Before the
// legacy generation was deleted this check exempted testnet, which meant a
// testnet deployment exercised code mainnet never runs — the exact reason a
// soak on it could not certify anything. Now both modes refuse identically:
// with canonical off a chain schedules no ingestion at all, and a silently
// idle chain looks exactly like a healthy one.
func requireCanonical(chain string, enabled bool, setting string) error {
	if enabled {
		return nil
	}
	return fmt.Errorf(
		"%s requires %s=true: canonical ingestion is the only ingestion path, "+
			"so without it this chain records nothing while appearing healthy",
		chain, setting)
}
