package evmsweep

import (
	"math"
	"testing"

	"github.com/google/uuid"
)

func TestNextPlanGenerationForObservationOrdersCanonicalEvidence(t *testing.T) {
	t.Parallel()
	observationID := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	blockID := uuid.MustParse("22222222-2222-4222-8222-222222222222")
	replacementObservationID := uuid.MustParse("33333333-3333-4333-8333-333333333333")
	replacementBlockID := uuid.MustParse("44444444-4444-4444-8444-444444444444")
	latest := latestPlanObservation{
		PlanGeneration: 7, ObservationID: observationID, BlockID: blockID,
		BlockPosition: 100, CheckpointVersion: 9,
	}

	for _, testCase := range []struct {
		name       string
		latest     latestPlanObservation
		candidate  uuid.UUID
		block      uuid.UUID
		position   int64
		checkpoint int64
		want       int64
		ok         bool
	}{
		{
			name: "first generation", candidate: replacementObservationID,
			block: replacementBlockID, position: 0, checkpoint: 1, want: 1, ok: true,
		},
		{
			name: "higher block", latest: latest, candidate: replacementObservationID,
			block: replacementBlockID, position: 101, checkpoint: 10, want: 8, ok: true,
		},
		{
			name: "same height canonical replacement", latest: latest,
			candidate: replacementObservationID, block: replacementBlockID,
			position: 100, checkpoint: 10, want: 8, ok: true,
		},
		{
			name: "lower block", latest: latest, candidate: replacementObservationID,
			block: replacementBlockID, position: 99, checkpoint: 10,
		},
		{
			name: "same block", latest: latest, candidate: replacementObservationID,
			block: blockID, position: 100, checkpoint: 10,
		},
		{
			name: "same observation", latest: latest, candidate: observationID,
			block: replacementBlockID, position: 101, checkpoint: 10,
		},
		{
			name: "checkpoint did not advance", latest: latest,
			candidate: replacementObservationID, block: replacementBlockID,
			position: 101, checkpoint: 9,
		},
		{
			name: "generation overflow", latest: latestPlanObservation{
				PlanGeneration: math.MaxInt64, ObservationID: observationID, BlockID: blockID,
				BlockPosition: 100, CheckpointVersion: 9,
			}, candidate: replacementObservationID, block: replacementBlockID,
			position: 101, checkpoint: 10,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			generation, ok := nextPlanGenerationForObservation(
				testCase.latest, testCase.candidate, testCase.block,
				testCase.position, testCase.checkpoint,
			)
			if generation != testCase.want || ok != testCase.ok {
				t.Fatalf("next generation = %d/%t, want %d/%t",
					generation, ok, testCase.want, testCase.ok)
			}
		})
	}
}
