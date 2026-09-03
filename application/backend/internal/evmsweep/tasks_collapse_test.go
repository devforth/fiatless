package evmsweep

import (
	"context"
	"testing"
)

// stubLaneWorker satisfies laneWorker with no-op methods. It exists only so
// TestCollapsedSweepTasksKeepEveryRegisteredName can call sweepTasks without
// standing up a real chain worker.
type stubLaneWorker struct{ proves bool }

func (stubLaneWorker) QueueSessions(context.Context) error      { return nil }
func (stubLaneWorker) ReserveNext(context.Context) error        { return nil }
func (stubLaneWorker) PlanNext(context.Context) error           { return nil }
func (stubLaneWorker) ProcessNext(context.Context) error        { return nil }
func (stubLaneWorker) SettleNext(context.Context) error         { return nil }
func (stubLaneWorker) RecoverExpired(context.Context) error     { return nil }
func (stubLaneWorker) TerminaliseExpired(context.Context) error { return nil }
func (w stubLaneWorker) provesExpiryUnsent() bool               { return w.proves }

func TestCollapsedSweepTasksKeepEveryRegisteredName(t *testing.T) {
	// Task names are the scheduler's identity and appear in task_health rows
	// and readiness. Renaming one silently retires a lane, so the collapse
	// must be name-for-name identical to what the three builders produced.
	want := map[string][]string{
		// Tron is the one family whose no-send proof the schema reads, so it
		// alone schedules the expiry loop -- the loop that releases a wedged
		// fee hold. Its absence is silent, which is why it is pinned here.
		"tron": {
			"canonical-tron-sweep-session", "canonical-tron-sweep-reserve",
			"canonical-tron-sweep-planning", "canonical-tron-sweep-broadcast",
			"canonical-tron-sweep-settlement", "canonical-tron-sweep-recovery",
			"canonical-tron-sweep-expiry",
		},
		"solana": {
			"canonical-solana-sweep-session", "canonical-solana-sweep-reserve",
			"canonical-solana-sweep-planning", "canonical-solana-sweep-broadcast",
			"canonical-solana-sweep-settlement", "canonical-solana-sweep-recovery",
		},
		"xrpl": {
			"canonical-xrpl-sweep-session", "canonical-xrpl-sweep-reserve",
			"canonical-xrpl-sweep-planning", "canonical-xrpl-sweep-broadcast",
			"canonical-xrpl-sweep-settlement", "canonical-xrpl-sweep-recovery",
		},
	}
	for chain, names := range want {
		t.Run(chain, func(t *testing.T) {
			got := sweepTasks(chain, stubLaneWorker{proves: chain == "tron"}, LaneTaskConfig{})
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
