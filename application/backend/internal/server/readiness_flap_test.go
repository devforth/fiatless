package server

import "testing"

// One failure, or two, leaves the replica taking traffic.
func TestALaneUnreadiesItsReplicaAtTheThirdFailureInARow(t *testing.T) {
	for failures, unready := range []bool{false, false, false, true} {
		row := taskHealthRow{State: "failed", CycleDelaySeconds: 10, TimeoutSeconds: 30, ConsecutiveFailures: failures}
		if reason := unhealthyTask(row); (reason != "") != unready {
			t.Errorf("%d failures in a row: unhealthyTask = %q, want un-ready %t", failures, reason, unready)
		}
	}
}

func TestMostlyFailingLaneIsNamedEvenWhenTheStreakRuleCannotSeeIt(t *testing.T) {
	age := func(seconds float64) *float64 { return &seconds }
	base := taskHealthRow{CycleDelaySeconds: 10, TimeoutSeconds: 30}

	for _, probe := range []struct {
		name string
		row  taskHealthRow
		want bool
	}{
		{
			name: "the sweep lane's real shape: failing most runs, right now",
			row:  taskHealthRow{CycleDelaySeconds: 10, TimeoutSeconds: 30, FailureCount: 676, SuccessCount: 118, FailureAgeSeconds: age(5)},
			want: true,
		},
		{
			name: "a healthy lane that has never failed",
			row:  base,
			want: false,
		},
		{
			name: "one transient blip against a long healthy history is not named",
			row:  taskHealthRow{CycleDelaySeconds: 10, TimeoutSeconds: 30, FailureCount: 3, SuccessCount: 4000, FailureAgeSeconds: age(5)},
			want: false,
		},
		{
			name: "an old outage the lane recovered from is not named forever",
			row:  taskHealthRow{CycleDelaySeconds: 10, TimeoutSeconds: 30, FailureCount: 676, SuccessCount: 118, FailureAgeSeconds: age(86400)},
			want: false,
		},
		{
			name: "exactly even is not 'more often than', so it stays quiet",
			row:  taskHealthRow{CycleDelaySeconds: 10, TimeoutSeconds: 30, FailureCount: 50, SuccessCount: 50, FailureAgeSeconds: age(5)},
			want: false,
		},
	} {
		if got := mostlyFailing(probe.row); got != probe.want {
			t.Errorf("%s: mostlyFailing = %v, want %v", probe.name, got, probe.want)
		}
	}
}
