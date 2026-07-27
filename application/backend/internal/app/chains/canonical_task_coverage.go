package chains

import (
	"fmt"

	"fiatless/internal/config"
	"fiatless/internal/tasks"
)

// validateCanonicalTaskCoverage proves that canonical mode owns a chain's
// schedule EXACTLY — no legacy task beside it, and no canonical loop missing.
//
// # What each half of "exactly" is for
//
// An EXTRA task is the double-count hazard. Bitcoin's legacy block parser and
// Solana's legacy transactions task write deposits for the same network on a
// different model, so running either alongside the canonical scanner credits
// every deposit twice. Both chains already return early when a bundle exists,
// which is why this is a proof rather than a fix: it turns "we believe the early
// return covers it" into a startup failure if it ever stops covering it.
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

// canonicalScannerTasks are the three loops every canonical runtime schedules
// per network. Stated once here because all four chains name them identically
// apart from the chain segment.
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

// requireCanonicalOnMainnet refuses a mainnet chain that is not running
// canonical ingestion.
//
// # Why this is a startup failure rather than a warning
//
// Every correctness property Fiatless v1 claims is a property of the CANONICAL
// lane. With it off, a chain does one of two things, and both are wrong on
// mainnet:
//
//   - EVM, Tron and Solana fall back to LEGACY ingestion. That path writes a
//     different model of a deposit — among other things its gas accounting is
//     invisible to the ledger's own SUM(amount) — and none of the spend gates,
//     reorg reversal, or settlement proofs built for v1 apply to it.
//   - Bitcoin and XRPL schedule NOTHING. The chain is configured, its wallets
//     exist, deposits arrive, and not one of them is ever recorded. No error is
//     produced anywhere, because from the scheduler's point of view a chain
//     contributing no tasks is a chain with nothing to do.
//
// The second is the worse failure and the reason this is not merely a
// deprecation notice: a silently idle chain looks exactly like a healthy one.
//
// Testnet is deliberately exempt. The legacy path is still how existing
// deployments run, and forcing canonical everywhere would make every
// development environment need a full node.
func requireCanonicalOnMainnet(chain string, mode config.Mode, enabled bool, setting string) error {
	if mode != config.ModeMainnet || enabled {
		return nil
	}
	return fmt.Errorf(
		"mainnet %s requires %s=true: without the canonical runtime this chain "+
			"either falls back to legacy ingestion, whose accounting v1's money "+
			"safeguards do not cover, or records nothing at all while appearing healthy",
		chain, setting)
}
