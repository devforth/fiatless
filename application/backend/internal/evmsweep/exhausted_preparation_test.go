package evmsweep

import (
	"testing"

	"github.com/google/uuid"
)

func TestAnExhaustedCandidateTheTriggerRefusesCannotBlockTheWindow(t *testing.T) {
	t.Parallel()
	window := []exhaustedPreparationCandidate{{ExecutionID: uuid.New()}, {ExecutionID: uuid.New()}}
	seen := map[uuid.UUID]bool{}
	for range 200 {
		seen[pickExhaustedCandidate(window).ExecutionID] = true
	}
	if len(seen) != len(window) {
		t.Fatalf("200 picks reached %d of %d candidates; a refused first row would block the rest",
			len(seen), len(window))
	}
}
