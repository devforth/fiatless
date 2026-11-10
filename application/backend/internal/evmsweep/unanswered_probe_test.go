package evmsweep

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
)

// A plan-block probe that goes unanswered is named once per token until it answers, and again when it next does not.
func TestAnUnansweredTreasuryProbeIsNamedOncePerEpisode(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	w := &SweepWorker{unansweredProbes: new(sync.Map)}
	target := treasuryProbeTarget{ChainAssetID: uuid.New(), Symbol: "USDT"}
	unanswered := errors.New("429 Too Many Requests")

	w.warnUnansweredProbe(target, unanswered)
	w.warnUnansweredProbe(target, unanswered)
	w.answeredProbe(target)
	w.answeredProbe(target)
	w.warnUnansweredProbe(target, unanswered)
	logged := logs.String()
	// An answer may be a refusal: its line claims nothing about the sweeps.
	if warned, answered := strings.Count(logged, "went unanswered"), strings.Count(logged, "answers again"); warned != 2 ||
		answered != 1 || strings.Contains(logged, "Too Many Requests") || strings.Contains(logged, "go on") {
		t.Fatalf("named the wait %d times and its end %d times, want 2 and 1, with no node text and no claim that "+
			"the sweeps go on:\n%s", warned, answered, logged)
	}
}
