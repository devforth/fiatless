package confirmationworker

import (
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
