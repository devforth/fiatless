package confirmationworker

import (
	"math"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/models"
)

// A count confirms at exactly its required depth, the inclusion block being the first.
func TestACountSnapshotConfirmsAtItsDepth(t *testing.T) {
	t.Parallel()
	inclusion, required := int64(100), int64(6)
	now := time.Now().UTC()
	snapshot := &models.ChainTransaction{InclusionPosition: &inclusion, RequiredConfirmationCount: &required}
	checkpoint := checkpointSnapshot{NextPosition: inclusion + required, NodeHeadsObservedAt: now}
	depth := inclusion + required - 1
	for _, step := range []struct {
		processed int64
		state     models.ChainTransactionState
	}{
		{depth - 1, models.ChainTransactionStateConfirming},
		{depth, models.ChainTransactionStateConfirmed},
	} {
		updates, confirmed, err := confirmationUpdates(snapshot, checkpoint, step.processed, now)
		if err != nil || confirmed != (step.state == models.ChainTransactionStateConfirmed) || updates["state"] != step.state {
			t.Fatalf("a count of %d processed through %d: confirmed %t, state %v, %v; want %s",
				required, step.processed, confirmed, updates["state"], err, step.state)
		}
	}
}

// A required position past int64 is written as none, which the schema refuses, and never wraps negative.
func TestARequiredPositionPastInt64IsNotWritten(t *testing.T) {
	t.Parallel()
	inclusion, required := int64(math.MaxInt64-1), int64(6)
	now := time.Now().UTC()
	snapshot := &models.ChainTransaction{InclusionPosition: &inclusion, RequiredConfirmationCount: &required}
	updates, _, err := confirmationUpdates(snapshot, checkpointSnapshot{NodeHeadsObservedAt: now}, inclusion-1, now)
	if err != nil {
		t.Fatal(err)
	}
	if position, _ := updates["required_position"].(*int64); position != nil {
		t.Fatalf("required position %d; want none: %d plus %d confirmations passes int64", *position, inclusion, required)
	}
}
