package chains

import (
	"fmt"

	"fiatless/internal/tasks"
)

// Exact match: an extra task credits every deposit twice, a missing one stalls silently.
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

func canonicalScannerTasks(chain, networkID string) []string {
	return []string{
		"canonical-" + chain + "-live-" + networkID,
		"canonical-" + chain + "-confirmation-" + networkID,
		"canonical-" + chain + "-watchdog-" + networkID,
		"canonical-" + chain + "-custody-evaluation-" + networkID,
	}
}

var (
	_ TaskSetValidator = (*bitcoinChain)(nil)
	_ TaskSetValidator = (*solanaChain)(nil)
	_ TaskSetValidator = (*xrplChain)(nil)
	_ TaskSetValidator = (*tronChain)(nil)
	_ TaskSetValidator = (*evmChain)(nil)
)

func requireCanonical(chain string, enabled bool, setting string) error {
	if enabled {
		return nil
	}
	return fmt.Errorf(
		"%s requires %s=true: canonical ingestion is the only ingestion path, "+
			"so without it this chain records nothing while appearing healthy",
		chain, setting)
}
