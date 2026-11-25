package evmsweep

import (
	"context"
	"testing"
)

type stubLaneWorker struct{}

func (stubLaneWorker) QueueSessions(context.Context) error      { return nil }
func (stubLaneWorker) ReserveNext(context.Context) error        { return nil }
func (stubLaneWorker) PlanNext(context.Context) error           { return nil }
func (stubLaneWorker) ProcessNext(context.Context) error        { return nil }
func (stubLaneWorker) SettleNext(context.Context) error         { return nil }
func (stubLaneWorker) RecoverExpired(context.Context) error     { return nil }
func (stubLaneWorker) TerminaliseExpired(context.Context) error { return nil }
func (stubLaneWorker) AdoptLanded(context.Context) error        { return nil }

func (stubLaneWorker) ReleaseUnpreparableSweeps(context.Context) error { return nil }

func TestCollapsedSweepTasksKeepEveryRegisteredName(t *testing.T) {
	t.Parallel()
	// Task names are the scheduler's identity: renaming one silently retires a lane.
	want := map[string][]string{
		// Every family needs the expiry loop: it releases the fee hold of a leg rejected before send.
		"tron": {
			"canonical-tron-sweep-session", "canonical-tron-sweep-reserve",
			"canonical-tron-sweep-planning", "canonical-tron-sweep-broadcast",
			"canonical-tron-sweep-settlement", "canonical-tron-sweep-recovery",
			"canonical-tron-sweep-expiry", "canonical-tron-sweep-reconciliation",
			"canonical-tron-sweep-unpreparable",
		},
		"solana": {
			"canonical-solana-sweep-session", "canonical-solana-sweep-reserve",
			"canonical-solana-sweep-planning", "canonical-solana-sweep-broadcast",
			"canonical-solana-sweep-settlement", "canonical-solana-sweep-recovery",
			"canonical-solana-sweep-expiry", "canonical-solana-sweep-reconciliation",
			"canonical-solana-sweep-unpreparable",
		},
		"xrpl": {
			"canonical-xrpl-sweep-session", "canonical-xrpl-sweep-reserve",
			"canonical-xrpl-sweep-planning", "canonical-xrpl-sweep-broadcast",
			"canonical-xrpl-sweep-settlement", "canonical-xrpl-sweep-recovery",
			"canonical-xrpl-sweep-expiry", "canonical-xrpl-sweep-reconciliation",
			"canonical-xrpl-sweep-unpreparable",
		},
	}
	for chain, names := range want {
		t.Run(chain, func(t *testing.T) {
			got := sweepTasks(chain, stubLaneWorker{}, LaneTaskConfig{})
			if len(got) != len(names) {
				t.Fatalf("task count = %d, want %d", len(got), len(names))
			}
			seen := make(map[string]bool, len(got))
			for _, task := range got {
				seen[task.Name] = true
			}
			for _, name := range names {
				if !seen[name] {
					t.Errorf("missing task %q — this lane would never be scheduled", name)
				}
			}
		})
	}
}
